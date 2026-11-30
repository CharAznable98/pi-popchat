//go:build darwin

package main

/*
#cgo CFLAGS: -x objective-c
#cgo LDFLAGS: -framework AppKit -framework CoreGraphics -framework WebKit
#import <AppKit/AppKit.h>
#import <CoreGraphics/CoreGraphics.h>
#import <WebKit/WebKit.h>
static void popchatProbeTypeReady(void *pointer, bool panel, int attempt) {
 NSWindow *window = (__bridge NSWindow *)pointer;
 WKWebView *webView = [window valueForKey:@"webView"];
 NSString *characters = panel ? @"p" : @"m";
 unsigned short keyCode = panel ? 35 : 46;
 [webView evaluateJavaScript:@"(() => { const t = document.querySelector('textarea'); if (!t || t.disabled || document.documentElement.dataset.popchatPanelPending === 'true') return false; t.focus(); t.select(); return document.hasFocus() && document.activeElement === t; })()" completionHandler:^(id result, NSError *error) {
  if (error) return;
  if (![result boolValue]) {
   if (attempt < 40) dispatch_after(dispatch_time(DISPATCH_TIME_NOW, 50 * NSEC_PER_MSEC), dispatch_get_main_queue(), ^{ popchatProbeTypeReady(pointer, panel, attempt + 1); });
   return;
  }
  NSEvent *event = [NSEvent keyEventWithType:NSEventTypeKeyDown location:NSZeroPoint modifierFlags:0
    timestamp:NSProcessInfo.processInfo.systemUptime windowNumber:window.windowNumber context:nil
    characters:characters charactersIgnoringModifiers:characters isARepeat:NO keyCode:keyCode];
  [NSApp sendEvent:event];
 }];
}

static void popchatProbeClickComposer(void *pointer, int fixturePID, int attempt) {
 NSWindow *window = (__bridge NSWindow *)pointer;
 WKWebView *webView = [window valueForKey:@"webView"];
 [webView evaluateJavaScript:@"(() => { const t = document.querySelector('textarea'); if (!t || t.disabled || document.documentElement.dataset.popchatPanelPending === 'true') return null; const r = t.getBoundingClientRect(); return [r.x + r.width / 2, r.y + r.height / 2]; })()" completionHandler:^(id result, NSError *error) {
  if (error || !window.isVisible ||
      NSWorkspace.sharedWorkspace.frontmostApplication.processIdentifier != fixturePID) return;
  if (![result isKindOfClass:NSArray.class] || [result count] != 2) {
   if (attempt < 40) dispatch_after(dispatch_time(DISPATCH_TIME_NOW, 50 * NSEC_PER_MSEC), dispatch_get_main_queue(), ^{ popchatProbeClickComposer(pointer, fixturePID, attempt + 1); });
   return;
  }
  NSPoint local = NSMakePoint([result[0] doubleValue], [result[1] doubleValue]);
  if (!webView.isFlipped) local.y = NSHeight(webView.bounds) - local.y;
  if (!NSPointInRect(local, webView.bounds)) return;
  NSPoint point = [window convertPointToScreen:[webView convertPoint:local toView:nil]];
  CGPoint target = CGPointMake(point.x, NSMaxY(NSScreen.screens.firstObject.frame) - point.y);
  CGEventType types[] = {kCGEventLeftMouseDown, kCGEventLeftMouseUp};
  for (int i = 0; i < 2; i++) {
   CGEventRef event = CGEventCreateMouseEvent(NULL, types[i], target, kCGMouseButtonLeft);
   CGEventPost(kCGHIDEventTap, event);
   CFRelease(event);
  }
 }];
}

static bool popchatProbePostP(void *pointer) {
 NSWindow *window = (__bridge NSWindow *)pointer;
 if (!window.isKeyWindow) return false;
 for (int down = 1; down >= 0; down--) {
  CGEventRef event = CGEventCreateKeyboardEvent(NULL, 35, down);
  CGEventSetFlags(event, 0);
  CGEventPost(kCGHIDEventTap, event);
  CFRelease(event);
 }
 return true;
}
*/
import "C"

import (
	"fmt"

	"github.com/wailsapp/wails/v3/pkg/application"
)

func probeKeyboardInput(window *application.WebviewWindow, panel bool) {
	application.InvokeSync(func() {
		C.popchatProbeTypeReady(window.NativeWindow(), C.bool(panel), 0)
	})
}

func probePanelClickInput(d *Desktop, fixturePID int, record func(string, bool, string), wait func(func() bool) bool) {
	if !bool(C.CGPreflightPostEventAccess()) || !panelAboveFixture(d.panel, fixturePID) {
		record("panel-click-enables-input", false, "requires event posting access and the panel above the owned external fixture")
		return
	}
	application.InvokeSync(func() { C.popchatProbeClickComposer(d.panel.NativeWindow(), C.int(fixturePID), 0) })
	focused := wait(d.panel.IsFocused)
	var posted bool
	if focused {
		application.InvokeSync(func() { posted = bool(C.popchatProbePostP(d.panel.NativeWindow())) })
	}
	typed := posted && wait(func() bool {
		s := d.engine.Snapshot("panel").Current
		return s != nil && s.Draft == "p"
	})
	record("panel-click-enables-input", typed, fmt.Sprintf("panelKey=%v draftUpdated=%v", focused, typed))
}
