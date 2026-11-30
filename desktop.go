package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"pi-popchat/internal/agent/pi"
	"pi-popchat/internal/core"
)

type Desktop struct {
	mainWanted, panelWanted  bool
	panelActivationPending   bool
	panelActivationScreen    *application.Screen
	panelRevision            uint64
	panelPending             bool
	panelHiddenAt            time.Time
	panelHiddenApplied       time.Time
	panelWorkMu              sync.Mutex
	done                     chan struct{}
	app                      *application.App
	main, panel              *application.WebviewWindow
	engine                   *core.Engine
	mu                       sync.Mutex
	shortcut, errorText      string
	quitApproved, quitPrompt bool
	detectMu                 sync.Mutex
}

type panelInvocation uint8

const (
	panelFromMenu panelInvocation = iota
	panelFromShortcut
	panelFromSelection
)

func (d *Desktop) setError(s string) {
	d.mu.Lock()
	d.errorText = s
	d.mu.Unlock()
	d.app.Event.Emit("popchat:changed")
}
func (d *Desktop) Snapshot(view string) core.Snapshot {
	d.mu.Lock()
	revision := d.panelRevision
	pending := d.panelPending
	d.mu.Unlock()
	s := d.engine.Snapshot(view)
	s.SelectionPermission = selectionPermission(false)
	d.mu.Lock()
	s.PanelRevision = d.panelRevision
	s.PanelPending = pending || d.panelPending || revision != d.panelRevision
	if d.errorText != "" {
		s.Error = d.errorText
	}
	d.mu.Unlock()
	return s
}
func (d *Desktop) ReadMessageImage(sessionID, path string) (string, error) {
	return d.engine.ReadMessageImage(sessionID, path)
}
func (d *Desktop) SaveAttachment(name, mime, data string) (core.Attachment, error) {
	return d.engine.SaveAttachment(name, mime, data)
}
func (d *Desktop) Action(view, action string, p map[string]any) (core.Snapshot, error) {
	select {
	case <-d.done:
		return core.Snapshot{}, errors.New("应用正在退出")
	default:
	}
	if view != "main" && view != "panel" {
		return core.Snapshot{}, errors.New("未知窗口")
	}
	if p == nil {
		p = map[string]any{}
	}
	if action == "hide" {
		if view == "panel" {
			d.hidePanel()
		} else {
			d.hideMain()
		}
		return d.Snapshot(view), nil
	}
	str := func(k string) string { s, _ := p[k].(string); return s }
	d.mu.Lock()
	pending := view == "panel" && d.panelPending
	d.mu.Unlock()
	if pending && (action == "send" || action == "new" || action == "select" || action == "transfer" || action == "respond") {
		return core.Snapshot{}, errors.New("浮层会话正在恢复，请稍后重试")
	}
	sid := d.engine.CurrentID(view)
	if str("sessionId") != "" {
		sid = str("sessionId")
	}
	if (action == "send" || action == "draft") && str("id") != "" {
		sid = str("id")
	}
	var err error
	var submission *core.SubmissionReceipt
	switch action {
	case "new":
		var created string
		created, err = d.engine.NewSession(view, str("cwd"))
		if err == nil && d.engine.Snapshot(view).Environment.Available {
			go d.engine.Prepare(created)
		}
	case "select":
		err = d.engine.Select(view, str("id"))
		if err == nil {
			go d.engine.Prepare(str("id"))
		}
	case "send":
		var attachments []core.Attachment
		attachments, err = decodeAttachments(p["attachments"])
		if err != nil {
			return d.Snapshot(view), err
		}
		mid := str("clientMessageId")
		if mid == "" {
			mid = str("clientMessageID")
		}
		if mid == "" {
			mid = str("messageId")
		}
		if mid == "" {
			mid = str("clientId")
		}
		var revision *uint64
		if n, ok := p["expectedDraftRevision"].(float64); ok {
			v := uint64(n)
			revision = &v
		}
		submission, err = d.engine.SendWithReceipt(sid, str("text"), mid, attachments, revision)
	case "draft":
		var expected *string
		if x, ok := p["expectedDraft"].(string); ok {
			expected = &x
		}
		if x, ok := p["expected"].(string); ok {
			expected = &x
		}
		attachments, parseErr := decodeAttachments(p["attachments"])
		if parseErr != nil {
			return d.Snapshot(view), parseErr
		}
		var revision *uint64
		if n, ok := p["expectedDraftRevision"].(float64); ok {
			v := uint64(n)
			revision = &v
		}
		err = d.engine.DraftWithRevision(sid, str("text"), expected, attachments, revision)
	case "stop":
		err = d.engine.Stop(sid)
	case "insert", "removeQueued", "resumeQueue", "pauseQueue":
		err = d.engine.QueueAction(sid, action, str("messageId"))
	case "rename":
		err = d.engine.Rename(str("id"), str("title"))
	case "pin":
		v, _ := p["pinned"].(bool)
		err = d.engine.Pin(str("id"), v)
	case "delete":
		removeWorkspace, _ := p["removeWorkspace"].(bool)
		err = d.engine.DeleteWithWorkspace(str("id"), removeWorkspace)
	case "respond":
		cancelled, _ := p["cancelled"].(bool)
		err = d.engine.Respond(sid, str("requestId"), p["value"], cancelled)
	case "model":
		err = d.engine.SetModel(sid, str("provider"), str("id"))
	case "refreshAgent":
		d.refreshEnvironment()
		if d.engine.Snapshot(view).Environment.Available {
			err = d.engine.Refresh(sid)
		}
	case "selectionPermission":
		selectionPermission(true)
	case "settings":
		old := d.engine.Settings()
		next := old
		if raw, ok := p["selection"]; ok {
			b, encodeErr := json.Marshal(raw)
			if encodeErr != nil {
				return d.Snapshot(view), encodeErr
			}
			var config core.SelectionSettings
			if decodeErr := json.Unmarshal(b, &config); decodeErr != nil {
				return d.Snapshot(view), decodeErr
			}
			next.Selection = &config
		}
		if _, ok := p["shortcut"]; ok {
			next.Shortcut = str("shortcut")
		}
		if _, ok := p["piPath"]; ok {
			next.PiPath = str("piPath")
		}
		if next.Shortcut != old.Shortcut {
			err = d.setShortcut(next.Shortcut)
		}
		if err == nil {
			err = d.engine.SetSettings(next)
			if err != nil {
				_ = d.setShortcut(old.Shortcut)
			} else {
				d.configureSelection()
				go d.refreshEnvironment()
			}
		}
	case "chooseDirectory":
		var path string
		path, err = d.app.Dialog.OpenFile().CanChooseDirectories(true).CanChooseFiles(false).SetTitle("选择会话工作目录").PromptForSingleSelection()
		if err == nil && path != "" {
			err = d.engine.SetCWD(sid, path)
		}
	case "openFile", "revealFile":
		err = d.openPath(view, str("path"), action == "revealFile")
	case "openURL":
		err = openWebURL(str("url"))
	case "transfer":
		err = d.engine.Transfer()
		if err == nil {
			d.hidePanel()
			d.showMain()
		}
	case "showMain":
		d.showMain()
	case "quit":
		go d.app.Quit()
	default:
		err = fmt.Errorf("未知操作：%s", action)
	}
	snapshot := d.Snapshot(view)
	snapshot.Submission = submission
	return snapshot, err
}
func (d *Desktop) hidePanel() {
	application.InvokeSync(func() {
		visible := d.panel.IsVisible()
		d.mu.Lock()
		wasWanted := d.panelWanted
		d.panelWanted = false
		d.panelActivationPending = false
		d.panelActivationScreen = nil
		if wasWanted || visible {
			d.panelRevision++
			d.panelPending = false
			d.panelHiddenAt = time.Now()
		}
		revision, hiddenAt := d.panelRevision, d.panelHiddenAt
		d.mu.Unlock()
		d.panel.Hide()
		if wasWanted || visible {
			go d.resolvePanel(revision, hiddenAt, false)
		}
	})
}
func (d *Desktop) showPanel() {
	d.showPanelOn(activeWindowScreen(), panelFromMenu)
}
func (d *Desktop) showPanelOn(screen *application.Screen, invocation panelInvocation) {
	revision, hiddenAt := d.presentPanel(screen, invocation)
	go d.resolvePanel(revision, hiddenAt, true)
}

// Native presentation never waits for Engine, persistence, or Agent startup.
// A revision prevents an earlier open/hide from completing a later invocation.
func (d *Desktop) presentPanel(screen *application.Screen, invocation panelInvocation) (revision uint64, hiddenAt time.Time) {
	application.InvokeSync(func() {
		select {
		case <-d.done:
			return
		default:
		}
		focus := invocation == panelFromMenu
		reuse := invocation == panelFromSelection && nativePanelIsOrdered(d.panel)
		d.mu.Lock()
		d.panelRevision++
		d.panelPending = invocation != panelFromSelection
		revision, hiddenAt = d.panelRevision, d.panelHiddenAt
		d.panelWanted = true
		d.panelActivationPending = focus && !nativeApplicationIsActive()
		d.panelActivationScreen = nil
		if d.panelActivationPending {
			d.panelActivationScreen = screen
		}
		d.mu.Unlock()
		if !reuse && screen != nil {
			d.panel.SetScreen(screen)
		}
		// Even a selection whose backend session is ready needs one fresh view
		// before the previously displayed conversation may accept input.
		d.panel.ExecJS(fmt.Sprintf("document.documentElement.dataset.popchatPanelPending='true';window.dispatchEvent(new CustomEvent('popchat:panel-opening',{detail:{revision:%d,pending:true}}))", revision))
		if !reuse {
			// The nonactivating NSPanel orders forward without becoming key.
			d.panel.Show()
		}
		if focus {
			nativeActivateForPanel()
			d.panel.Focus()
			d.panel.ExecJS("document.querySelector('textarea')?.focus()")
		}
	})
	return
}

func (d *Desktop) resolvePanel(revision uint64, hiddenAt time.Time, show bool) {
	d.panelWorkMu.Lock()
	defer d.panelWorkMu.Unlock()
	d.mu.Lock()
	current := d.panelRevision == revision
	d.mu.Unlock()
	select {
	case <-d.done:
		return
	default:
	}
	if !current {
		return
	}
	if !hiddenAt.IsZero() {
		d.applyPanelHidden(hiddenAt)
	}
	if !show {
		return
	}
	err := d.engine.PanelShown()
	d.mu.Lock()
	current = d.panelRevision == revision
	if current {
		d.panelPending = false
	}
	d.mu.Unlock()
	select {
	case <-d.done:
		return
	default:
	}
	if !current {
		return
	}
	if err != nil {
		d.setError(err.Error())
	} else {
		d.app.Event.Emit("popchat:changed")
		sid := d.engine.CurrentID("panel")
		go d.engine.Prepare(sid)
	}
}

// Shutdown joins any older native lifecycle operation before saving the last
// actual hide time. Otherwise quitting immediately after hiding could lose it.
func (d *Desktop) flushPanelHidden() {
	d.panelWorkMu.Lock()
	defer d.panelWorkMu.Unlock()
	d.mu.Lock()
	hiddenAt := d.panelHiddenAt
	d.mu.Unlock()
	d.applyPanelHidden(hiddenAt)
}

// Caller holds panelWorkMu. A hide is an event, not a timestamp to replay on
// every show: selection submissions may already have reset Engine's timeout.
func (d *Desktop) applyPanelHidden(at time.Time) {
	d.mu.Lock()
	applied := d.panelHiddenApplied
	d.mu.Unlock()
	if at.IsZero() || at.Equal(applied) {
		return
	}
	d.engine.PanelHiddenAt(at)
	d.mu.Lock()
	d.panelHiddenApplied = at
	d.mu.Unlock()
}

func (d *Desktop) submitSelection(prompt string) (string, error) {
	d.panelWorkMu.Lock()
	defer d.panelWorkMu.Unlock()
	sid, err := d.engine.SubmitSelection(prompt)
	if err == nil {
		// Also invalidate a queued hide skipped by the newer selection intent.
		d.mu.Lock()
		d.panelHiddenApplied = d.panelHiddenAt
		d.mu.Unlock()
	}
	return sid, err
}

func (d *Desktop) showMain() {
	application.InvokeSync(func() {
		d.mu.Lock()
		d.mainWanted = true
		d.panelActivationPending = false
		d.panelActivationScreen = nil
		d.mu.Unlock()
		d.main.Show()
		d.main.Focus()
	})
}

// AppKit may restore the main window as key while activating the application.
// Complete a focused menu invocation using its original target screen.
func (d *Desktop) completePanelActivation() {
	application.InvokeSync(func() {
		select {
		case <-d.done:
			return
		default:
		}
		d.mu.Lock()
		pending := d.panelActivationPending && d.panelWanted
		screen := d.panelActivationScreen
		d.panelActivationPending = false
		d.panelActivationScreen = nil
		d.mu.Unlock()
		if !pending {
			return
		}
		if screen != nil {
			d.panel.SetScreen(screen)
		}
		d.panel.Focus()
		d.panel.ExecJS("document.querySelector('textarea')?.focus()")
	})
}
func (d *Desktop) hideMain() {
	application.InvokeSync(func() { d.mu.Lock(); d.mainWanted = false; d.mu.Unlock(); d.main.Hide() })
}
func (d *Desktop) applyVisibility(view string) {
	application.InvokeSync(func() {
		select {
		case <-d.done:
			return
		default:
		}
		d.mu.Lock()
		wanted := d.mainWanted
		w := d.main
		if view == "panel" {
			wanted = d.panelWanted
			w = d.panel
		}
		d.mu.Unlock()
		if wanted {
			w.Show()
		} else {
			w.Hide()
		}
	})
}

func (d *Desktop) togglePanel() {
	target := mouseScreen()
	current, _ := d.panel.GetScreen()
	if d.panel.IsVisible() && (target == nil || (current != nil && current.ID == target.ID)) {
		d.hidePanel()
		return
	}
	d.showPanelOn(target, panelFromShortcut)
}
func (d *Desktop) setShortcut(key string) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return errors.New("快捷键不能为空")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if key == d.shortcut {
		return nil
	}
	if err := d.app.GlobalShortcut.Register(key, d.togglePanel); err != nil {
		return fmt.Errorf("快捷键不可用或已被占用，请重新设置：%w", err)
	}
	if d.shortcut != "" {
		d.app.GlobalShortcut.Unregister(d.shortcut)
	}
	d.shortcut = key
	d.errorText = ""
	return nil
}
func (d *Desktop) shouldQuit() bool {
	d.mu.Lock()
	if d.quitApproved || d.engine == nil || d.engine.ActiveCount() == 0 {
		d.mu.Unlock()
		return true
	}
	if d.quitPrompt {
		d.mu.Unlock()
		return false
	}
	d.quitPrompt = true
	d.mu.Unlock()
	go func() {
		dialog := d.app.Dialog.Question().SetTitle("仍有任务正在执行").SetMessage("退出将中断任务。已保存的历史会保留，重新打开后不会自动重发消息。")
		dialog.AddButton("取消").SetAsCancel().SetAsDefault().OnClick(func() { d.mu.Lock(); d.quitPrompt = false; d.mu.Unlock() })
		dialog.AddButton("退出并中断").OnClick(func() { d.mu.Lock(); d.quitApproved = true; d.quitPrompt = false; d.mu.Unlock(); d.app.Quit() })
		dialog.Show()
	}()
	return false
}
func (d *Desktop) refreshEnvironment() {
	select {
	case <-d.done:
		return
	default:
	}
	d.detectMu.Lock()
	defer d.detectMu.Unlock()
	path := d.engine.Settings().PiPath
	var err error
	if path == "" {
		path, err = pi.Locate()
	}
	env := core.Environment{PiPath: path}
	if err == nil {
		path, err = filepath.Abs(path)
		env.PiPath = path
	}
	if err == nil {
		var info os.FileInfo
		info, err = os.Stat(path)
		if err == nil && (info.IsDir() || info.Mode()&0111 == 0) {
			err = errors.New("Pi 路径不是可执行文件")
		}
	}
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, path, "--version")
		cmd.Env = append(os.Environ(), "PATH="+filepath.Dir(path)+":"+os.Getenv("PATH")+":/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin")
		out, e := cmd.Output()
		err = e
		if e == nil {
			env.Version = strings.TrimSpace(string(out))
			if len(env.Version) > 160 {
				env.Version = env.Version[:160]
			}
			env.Available = true
		}
	}
	if err != nil {
		env.Error = "无法使用 Pi，请检查安装与配置后重新检测：" + err.Error()
	}
	d.engine.SetEnvironment(env)
}
func openWebURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return errors.New("仅支持 HTTP 或 HTTPS 链接")
	}
	return exec.Command("/usr/bin/open", u.String()).Run()
}
func (d *Desktop) openPath(view, raw string, reveal bool) error {
	if strings.HasPrefix(raw, "file:") {
		u, e := url.Parse(raw)
		if e != nil || u.Host != "" && u.Host != "localhost" {
			return errors.New("无效本地文件链接")
		}
		raw = u.Path
	}
	if strings.IndexByte(raw, 0) >= 0 || raw == "" {
		return errors.New("文件路径为空或无效")
	}
	if !filepath.IsAbs(raw) {
		s := d.engine.Snapshot(view)
		if s.Current == nil {
			return errors.New("未选择会话")
		}
		raw = filepath.Join(s.Current.CWD, raw)
	}
	path, err := filepath.Abs(raw)
	if err != nil {
		return err
	}
	if _, err = os.Stat(path); err != nil {
		return fmt.Errorf("文件不存在或不可访问：%w", err)
	}
	if reveal {
		return exec.Command("/usr/bin/open", "-R", path).Run()
	}
	return exec.Command("/usr/bin/open", path).Run()
}
func (d *Desktop) notify(sid, title, body string) {
	if d.panel.IsVisible() {
		return
	}
	if d.main.IsVisible() && d.main.IsFocused() && d.engine.CurrentID("main") == sid {
		return
	}
	sendNotification(sid, title, body)
}

func decodeAttachments(value any) ([]core.Attachment, error) {
	if value == nil {
		return []core.Attachment{}, nil
	}
	b, err := json.Marshal(value)
	if err != nil {
		return nil, errors.New("附件格式无效")
	}
	var attachments []core.Attachment
	if err = json.Unmarshal(b, &attachments); err != nil {
		return nil, errors.New("附件格式无效")
	}
	if attachments == nil {
		attachments = []core.Attachment{}
	}
	return attachments, nil
}

func (d *Desktop) notificationSelected(sid string) {
	select {
	case <-d.done:
		return
	default:
	}
	if d.engine.Select("main", sid) == nil {
		d.showMain()
	}
}
