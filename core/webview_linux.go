// Linux WebView backend in pure Go via purego's C-function bindings.
//
// This reimplements webview's GTK/WebKitGTK backend (gtk_webkitgtk.hh + the
// linux compat headers) by dlopen/dlsym-ing the system GTK and WebKitGTK shared
// objects directly, so glaze needs no cgo and no bundled libwebview.so on Linux.
// Detects the runtime stack: GTK4 + webkitgtk-6.0 when present, else GTK3 +
// webkit2gtk-4.1 (falling back to -4.0).

package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

const (
	gtkWindowToplevel = 0

	gPriorityHighIdle = 100
	gSourceRemove     = 0

	injectTopFrame        = 1 // WEBKIT_USER_CONTENT_INJECT_TOP_FRAME
	injectAtDocumentStart = 0 // WEBKIT_USER_SCRIPT_INJECT_AT_DOCUMENT_START

	gdkHintMaxSize   = 1 << 2 // GDK_HINT_MAX_SIZE
	gSignalMatchData = 1 << 4 // G_SIGNAL_MATCH_DATA

	// Default window size applied when the caller never calls SetSize, matching
	// the macOS backend and webview's dispatch_size_default.
	defaultWidth  = 640
	defaultHeight = 480
)

// gdkGeometry mirrors the C GdkGeometry struct (passed by pointer for MAX hint).
type gdkGeometry struct {
	MinWidth, MinHeight   int32
	MaxWidth, MaxHeight   int32
	BaseWidth, BaseHeight int32
	WidthInc, HeightInc   int32
	MinAspect, MaxAspect  float64
	WinGravity            int32
	_                     int32
}

// --- bound C functions -----------------------------------------------------

var (
	gIdleAddFull                     func(priority int, function, data, notify uintptr) uint32
	gMainContextIteration            func(context uintptr, mayBlock bool) bool
	gFree                            func(ptr uintptr)
	gGetPrgname                      func() uintptr
	gSetPrgname                      func(name string)
	gObjectRefSink                   func(obj uintptr) uintptr
	gObjectUnref                     func(obj uintptr)
	gSignalConnectData               func(instance uintptr, signal string, handler, data, destroy uintptr, flags int) uint64
	gSignalHandlersDisconnectMatched func(instance uintptr, mask int, signalID, detail uint32, closure, fn, data uintptr) uint32

	gtkInitCheck              func(argc, argv uintptr) bool
	gtkWindowNew              func(typ int) uintptr
	gtkWindowSetTitle         func(window uintptr, title string)
	gtkWindowSetResizable     func(window uintptr, resizable bool)
	gtkWindowResize           func(window uintptr, w, h int)
	gtkWidgetSetSizeRequest   func(widget uintptr, w, h int)
	gtkWindowSetGeometryHints func(window, widget uintptr, geom *gdkGeometry, mask int)
	gtkContainerAdd           func(container, widget uintptr)
	gtkContainerRemove        func(container, widget uintptr)
	gtkWidgetShow             func(widget uintptr)
	gtkWidgetGrabFocus        func(widget uintptr)
	gtkWindowPresent          func(window uintptr)
	gtkWindowClose            func(window uintptr)
	gtkOverlayNew             func() uintptr
	gtkOverlayAddOverlay      func(overlay, widget uintptr)
	gtkSpinnerNew             func() uintptr
	gtkSpinnerStart           func(spinner uintptr)
	gtkWidgetSetHalign        func(widget uintptr, align int)
	gtkWidgetSetValign        func(widget uintptr, align int)

	// GTK 4 variants (bound + used only when gtk4 is true).
	gtk4                    bool
	gtkInitCheck0           func() bool
	gtkWindowNew0           func() uintptr
	gtkWindowSetChild       func(window, widget uintptr)
	gtkWidgetSetVisible     func(widget uintptr, visible bool)
	gtkWindowSetDefaultSize func(window uintptr, w, h int)
	gtkOverlaySetChild      func(overlay, child uintptr)
	gtkOverlayRemoveOverlay func(overlay, widget uintptr)
	webkitRegisterHandler3  func(manager uintptr, name string, world uintptr)

	webkitWebViewNew                              func() uintptr
	webkitWebViewNewEphemeral                     func(sandbox bool) (webview, source uintptr) // set in registerEphemeralFuncs
	webkitWebContextGetDefault                    func() uintptr
	webkitWebContextSetSandboxEnabled             func(ctx uintptr, enabled bool) // nil on 6.0, which always sandboxes
	webkitWebViewGetUserContentManager            func(webview uintptr) uintptr
	webkitWebViewGetSettings                      func(webview uintptr) uintptr
	webkitSettingsSetJavascriptCanAccessClipboard func(settings uintptr, enabled bool)
	webkitSettingsSetJavascriptCanOpenWindows     func(settings uintptr, enabled bool)
	webkitSettingsSetEnableWriteConsoleToStdout   func(settings uintptr, enabled bool)
	webkitSettingsSetEnableDeveloperExtras        func(settings uintptr, enabled bool)
	webkitWebViewLoadURI                          func(webview uintptr, uri string)
	webkitWebViewGoBack                           func(webview uintptr)
	webkitWebViewSetZoomLevel                     func(webview uintptr, level float64)
	webkitWebViewGoForward                        func(webview uintptr)
	webkitWebViewReload                           func(webview uintptr)
	webkitWebViewStopLoading                      func(webview uintptr)
	webkitWebViewLoadHTML                         func(webview uintptr, html string, baseURI uintptr)
	webkitWebViewGetURI                           func(webview uintptr) uintptr
	webkitWebViewIsLoading                        func(webview uintptr) bool
	webkitSettingsSetEnableBackForwardGestures    func(settings uintptr, enabled bool) // nil before WebKitGTK 2.24
	webkitScriptDialogGetDialogType               func(dialog uintptr) int32
	webkitScriptDialogGetMessage                  func(dialog uintptr) uintptr
	webkitScriptDialogConfirmSetConfirmed         func(dialog uintptr, confirmed bool)
	webkitScriptDialogPromptGetDefaultText        func(dialog uintptr) uintptr
	webkitScriptDialogPromptSetText               func(dialog uintptr, text string)
	webkitUserContentManagerRegisterHandler       func(manager uintptr, name string)
	webkitUserContentManagerAddScript             func(manager, script uintptr)
	webkitUserContentManagerRemoveAllScripts      func(manager uintptr)
	webkitUserScriptNew                           func(source string, frames, time int, allow, block uintptr) uintptr
	webkitUserScriptUnref                         func(script uintptr)
	webkitJavascriptResultGetJSValue              func(result uintptr) uintptr

	webkitWebViewEvaluateJavascript func(webview uintptr, script string, length int, world, source, cancellable, callback, userData uintptr)
	webkitWebViewRunJavascript      func(webview uintptr, script string, cancellable, callback, userData uintptr)
	haveEvaluateJavascript          bool

	jscValueToString func(value uintptr) uintptr

	webkitNavigationActionGetRequest func(action uintptr) uintptr
	webkitWebViewGetFindController   func(webview uintptr) uintptr
	webkitWebViewGetSession          func(webview uintptr) uintptr // context (4.x) or network session (6.0)
	webkitSessionGetDataManager      func(session uintptr) uintptr
	webkitSessionGetCookieManager    func(session uintptr) uintptr
	webkitDataManagerGetBaseDataDir  func(manager uintptr) uintptr
	webkitDataManagerGetLocalStorage func(manager uintptr) uintptr // 4.x only; nil when absent
	webkitCookieManagerSetPersistent func(cm uintptr, filename string, storage int)
	webkitDownloadGetWebView         func(download uintptr) uintptr
	webkitDownloadCancel             func(download uintptr)
	webkitDownloadSetDestination     func(download uintptr, dest string)
	webkitDownloadSetAllowOverwrite  func(download uintptr, allowed bool)
	webkitFindControllerSearch       func(fc uintptr, text string, options, maxMatches uint32)
	webkitFindControllerSearchNext   func(fc uintptr)
	webkitFindControllerSearchPrev   func(fc uintptr)
	webkitFindControllerSearchFinish func(fc uintptr)
	webkitURIRequestGetURI           func(request uintptr) uintptr

	webkitNetworkErrorQuark func() uint32
	webkitPolicyErrorQuark  func() uint32
)

// --- one-time init ---------------------------------------------------------

var (
	initOnce     sync.Once
	initErr      error
	uiThreadOnce sync.Once
	uiThreadID   int // the GTK thread, for onUIThread

	dispatchSourceFn uintptr
	messageHandlerFn uintptr
	windowDestroyFn  uintptr
	loadChangedFn    uintptr
	uriChangedFn     uintptr
	scriptDialogFn   uintptr
	loadFailedFn     uintptr
	loadTLSFailedFn  uintptr
	createFn         uintptr
	foundTextFn      uintptr
	downloadStartFn  uintptr
	downloadDestFn   uintptr
	downloadFailFn   uintptr
	downloadDoneFn   uintptr
	notFoundTextFn   uintptr

	// Library handles kept after ensureInit so other files (e.g. the file
	// dialogs in dialog_linux.go and theme sync in theme_linux.go) can lazily
	// resolve extra symbols without re-dlopening or duplicating the
	// soname-selection logic.
	gtkLib, glibLib, gobjectLib, webkitLib uintptr
)

func openFirst(names ...string) (uintptr, error) {
	var lastErr error
	for _, n := range names {
		h, err := purego.Dlopen(n, purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err == nil {
			return h, nil
		}
		lastErr = err
	}
	return 0, fmt.Errorf("webview: none of %v could be loaded: %w", names, lastErr)
}

// errNoWebKit marks a stack whose webkit library is missing: nothing of that
// stack was loaded, so the other one may still be tried.
var errNoWebKit = errors.New("webview: WebKitGTK not found")

// loadGTK4Stack loads GTK4 + webkitgtk-6.0, probing webkit first so that
// libgtk-4 is loaded only when its webkit is present.
func loadGTK4Stack() (gtk, webkit, jsc uintptr, err error) {
	webkit, err = openFirst("libwebkitgtk-6.0.so.4")
	if err != nil {
		return 0, 0, 0, fmt.Errorf("%w: %w", errNoWebKit, err)
	}
	gtk4 = true
	gtk, err = openFirst("libgtk-4.so.1")
	if err != nil {
		return 0, 0, 0, err
	}
	jsc, err = openFirst("libjavascriptcoregtk-6.0.so.1")
	return gtk, webkit, jsc, err
}

// loadGTK3Stack loads GTK3 + webkit2gtk-4.1 (or 4.0), probing webkit first so
// that libgtk-3 is loaded only when its webkit is present.
func loadGTK3Stack() (gtk, webkit, jsc uintptr, err error) {
	webkit, err = openFirst("libwebkit2gtk-4.1.so.0", "libwebkit2gtk-4.0.so.37")
	if err != nil {
		return 0, 0, 0, fmt.Errorf("%w: %w", errNoWebKit, err)
	}
	gtk, err = openFirst("libgtk-3.so.0")
	if err != nil {
		return 0, 0, 0, err
	}
	jsc, err = openFirst("libjavascriptcoregtk-4.1.so.0", "libjavascriptcoregtk-4.0.so.18")
	return gtk, webkit, jsc, err
}

// Init loads the system GTK + WebKitGTK libraries and resolves all symbols.
// Safe to call multiple times; New calls it.
func Init() error { return ensureInit() }

func ensureInit() error { return ensureInitPreferring(false) }

// ensureInitPreferring is ensureInit with a stack preference that only the
// first call in the process can act on: preferGTK3 tries GTK3 +
// webkit2gtk-4.x before GTK4 + webkitgtk-6.0 (see Options.DisableThrottling).
func ensureInitPreferring(preferGTK3 bool) error {
	initOnce.Do(func() {
		glib, err := openFirst("libglib-2.0.so.0")
		if err != nil {
			initErr = err
			return
		}
		gobject, err := openFirst("libgobject-2.0.so.0")
		if err != nil {
			initErr = err
			return
		}
		// Prefer the GTK4 + webkitgtk-6.0 stack; fall back to GTK3 + webkit2gtk-4.x.
		//
		// The deciding probe is the webkit library, NOT libgtk-4. A GTK3 desktop
		// commonly also has libgtk-4 installed (for newer apps), and dlopen-ing
		// both GTK3 and GTK4 into the same process corrupts the GObject type
		// system and crashes gtk_init ("cannot register existing type
		// 'GdkDisplayManager'"). So load libgtk-4 only when webkitgtk-6.0 is
		// actually present -- otherwise GTK4 never enters the process. The same
		// holds the other way round when preferGTK3 probes webkit2gtk first: a
		// failed dlopen leaves nothing loaded.
		var gtk, webkit, jsc uintptr
		first, second := loadGTK4Stack, loadGTK3Stack
		if preferGTK3 {
			first, second = loadGTK3Stack, loadGTK4Stack
		}
		gtk, webkit, jsc, err = first()
		if errors.Is(err, errNoWebKit) {
			gtk, webkit, jsc, err = second()
		}
		if err != nil {
			initErr = err
			return
		}

		gtkLib, glibLib, gobjectLib, webkitLib = gtk, glib, gobject, webkit

		purego.RegisterLibFunc(&gIdleAddFull, glib, "g_idle_add_full")
		purego.RegisterLibFunc(&gMainContextIteration, glib, "g_main_context_iteration")
		purego.RegisterLibFunc(&gFree, glib, "g_free")
		purego.RegisterLibFunc(&gGetPrgname, glib, "g_get_prgname")
		purego.RegisterLibFunc(&gSetPrgname, glib, "g_set_prgname")
		purego.RegisterLibFunc(&gObjectRefSink, gobject, "g_object_ref_sink")
		purego.RegisterLibFunc(&gObjectUnref, gobject, "g_object_unref")
		purego.RegisterLibFunc(&gSignalConnectData, gobject, "g_signal_connect_data")
		// g_signal_handlers_disconnect_by_data is a macro, not a symbol.
		purego.RegisterLibFunc(&gSignalHandlersDisconnectMatched, gobject, "g_signal_handlers_disconnect_matched")

		if gtk4 {
			purego.RegisterLibFunc(&gtkInitCheck0, gtk, "gtk_init_check")
			purego.RegisterLibFunc(&gtkWindowNew0, gtk, "gtk_window_new")
			purego.RegisterLibFunc(&gtkWindowSetChild, gtk, "gtk_window_set_child")
			purego.RegisterLibFunc(&gtkWidgetSetVisible, gtk, "gtk_widget_set_visible")
			purego.RegisterLibFunc(&gtkWindowSetDefaultSize, gtk, "gtk_window_set_default_size")
			purego.RegisterLibFunc(&gtkOverlaySetChild, gtk, "gtk_overlay_set_child")
			purego.RegisterLibFunc(&gtkOverlayRemoveOverlay, gtk, "gtk_overlay_remove_overlay")
		} else {
			purego.RegisterLibFunc(&gtkInitCheck, gtk, "gtk_init_check")
			purego.RegisterLibFunc(&gtkWindowNew, gtk, "gtk_window_new")
			purego.RegisterLibFunc(&gtkContainerAdd, gtk, "gtk_container_add")
			purego.RegisterLibFunc(&gtkContainerRemove, gtk, "gtk_container_remove")
			purego.RegisterLibFunc(&gtkWidgetShow, gtk, "gtk_widget_show")
			purego.RegisterLibFunc(&gtkWindowResize, gtk, "gtk_window_resize")
			purego.RegisterLibFunc(&gtkWindowSetGeometryHints, gtk, "gtk_window_set_geometry_hints")
		}
		purego.RegisterLibFunc(&gtkWindowSetTitle, gtk, "gtk_window_set_title")
		purego.RegisterLibFunc(&gtkWindowSetResizable, gtk, "gtk_window_set_resizable")
		purego.RegisterLibFunc(&gtkWidgetSetSizeRequest, gtk, "gtk_widget_set_size_request")
		purego.RegisterLibFunc(&gtkWidgetGrabFocus, gtk, "gtk_widget_grab_focus")
		// Present exists in GTK3 and GTK4 alike, so no version split here.
		purego.RegisterLibFunc(&gtkWindowPresent, gtk, "gtk_window_present")
		purego.RegisterLibFunc(&gtkWindowClose, gtk, "gtk_window_close")
		purego.RegisterLibFunc(&gtkOverlayNew, gtk, "gtk_overlay_new")
		purego.RegisterLibFunc(&gtkOverlayAddOverlay, gtk, "gtk_overlay_add_overlay")
		purego.RegisterLibFunc(&gtkSpinnerNew, gtk, "gtk_spinner_new")
		purego.RegisterLibFunc(&gtkSpinnerStart, gtk, "gtk_spinner_start")
		purego.RegisterLibFunc(&gtkWidgetSetHalign, gtk, "gtk_widget_set_halign")
		purego.RegisterLibFunc(&gtkWidgetSetValign, gtk, "gtk_widget_set_valign")

		purego.RegisterLibFunc(&webkitWebViewNew, webkit, "webkit_web_view_new")
		registerEphemeralFuncs(webkit, gobject)
		purego.RegisterLibFunc(&webkitWebViewGetUserContentManager, webkit, "webkit_web_view_get_user_content_manager")
		purego.RegisterLibFunc(&webkitWebViewGetSettings, webkit, "webkit_web_view_get_settings")
		purego.RegisterLibFunc(&webkitSettingsSetJavascriptCanAccessClipboard, webkit, "webkit_settings_set_javascript_can_access_clipboard")
		purego.RegisterLibFunc(&webkitSettingsSetJavascriptCanOpenWindows, webkit, "webkit_settings_set_javascript_can_open_windows_automatically")
		purego.RegisterLibFunc(&webkitSettingsSetEnableWriteConsoleToStdout, webkit, "webkit_settings_set_enable_write_console_messages_to_stdout")
		purego.RegisterLibFunc(&webkitSettingsSetEnableDeveloperExtras, webkit, "webkit_settings_set_enable_developer_extras")
		purego.RegisterLibFunc(&webkitWebViewLoadURI, webkit, "webkit_web_view_load_uri")
		purego.RegisterLibFunc(&webkitWebViewGoBack, webkit, "webkit_web_view_go_back")
		purego.RegisterLibFunc(&webkitWebViewSetZoomLevel, webkit, "webkit_web_view_set_zoom_level")
		purego.RegisterLibFunc(&webkitWebViewGoForward, webkit, "webkit_web_view_go_forward")
		purego.RegisterLibFunc(&webkitWebViewReload, webkit, "webkit_web_view_reload")
		purego.RegisterLibFunc(&webkitWebViewStopLoading, webkit, "webkit_web_view_stop_loading")
		purego.RegisterLibFunc(&webkitWebViewLoadHTML, webkit, "webkit_web_view_load_html")
		purego.RegisterLibFunc(&webkitWebViewGetURI, webkit, "webkit_web_view_get_uri")
		purego.RegisterLibFunc(&webkitWebViewIsLoading, webkit, "webkit_web_view_is_loading")
		purego.RegisterLibFunc(&webkitWebContextGetDefault, webkit, "webkit_web_context_get_default")
		_, sandboxErr := purego.Dlsym(webkit, "webkit_web_context_set_sandbox_enabled")
		if !gtk4 && sandboxErr == nil {
			purego.RegisterLibFunc(&webkitWebContextSetSandboxEnabled, webkit, "webkit_web_context_set_sandbox_enabled")
		}
		_, symErr := purego.Dlsym(webkit, "webkit_settings_set_enable_back_forward_navigation_gestures")
		if symErr == nil {
			purego.RegisterLibFunc(&webkitSettingsSetEnableBackForwardGestures, webkit, "webkit_settings_set_enable_back_forward_navigation_gestures")
		}
		purego.RegisterLibFunc(&webkitScriptDialogGetDialogType, webkit, "webkit_script_dialog_get_dialog_type")
		purego.RegisterLibFunc(&webkitScriptDialogGetMessage, webkit, "webkit_script_dialog_get_message")
		purego.RegisterLibFunc(&webkitScriptDialogConfirmSetConfirmed, webkit, "webkit_script_dialog_confirm_set_confirmed")
		purego.RegisterLibFunc(&webkitScriptDialogPromptGetDefaultText, webkit, "webkit_script_dialog_prompt_get_default_text")
		purego.RegisterLibFunc(&webkitScriptDialogPromptSetText, webkit, "webkit_script_dialog_prompt_set_text")
		purego.RegisterLibFunc(&webkitUserContentManagerAddScript, webkit, "webkit_user_content_manager_add_script")
		purego.RegisterLibFunc(&webkitUserContentManagerRemoveAllScripts, webkit, "webkit_user_content_manager_remove_all_scripts")
		purego.RegisterLibFunc(&webkitUserScriptNew, webkit, "webkit_user_script_new")
		purego.RegisterLibFunc(&webkitUserScriptUnref, webkit, "webkit_user_script_unref")
		if gtk4 {
			// GTK4: the script-message callback delivers a JSCValue* directly, and
			// the handler registration takes a world-name argument.
			purego.RegisterLibFunc(&webkitRegisterHandler3, webkit, "webkit_user_content_manager_register_script_message_handler")
		} else {
			purego.RegisterLibFunc(&webkitUserContentManagerRegisterHandler, webkit, "webkit_user_content_manager_register_script_message_handler")
			purego.RegisterLibFunc(&webkitJavascriptResultGetJSValue, webkit, "webkit_javascript_result_get_js_value")
		}

		_, e := purego.Dlsym(webkit, "webkit_web_view_evaluate_javascript")
		if e == nil {
			purego.RegisterLibFunc(&webkitWebViewEvaluateJavascript, webkit, "webkit_web_view_evaluate_javascript")
			haveEvaluateJavascript = true
		} else {
			purego.RegisterLibFunc(&webkitWebViewRunJavascript, webkit, "webkit_web_view_run_javascript")
		}

		purego.RegisterLibFunc(&jscValueToString, jsc, "jsc_value_to_string")
		purego.RegisterLibFunc(&webkitNetworkErrorQuark, webkit, "webkit_network_error_quark")
		purego.RegisterLibFunc(&webkitNavigationActionGetRequest, webkit, "webkit_navigation_action_get_request")
		purego.RegisterLibFunc(&webkitWebViewGetFindController, webkit, "webkit_web_view_get_find_controller")
		registerDownloadFuncs(webkit)
		registerMediaFuncs(webkit, gobject)
		purego.RegisterLibFunc(&webkitFindControllerSearch, webkit, "webkit_find_controller_search")
		purego.RegisterLibFunc(&webkitFindControllerSearchNext, webkit, "webkit_find_controller_search_next")
		purego.RegisterLibFunc(&webkitFindControllerSearchPrev, webkit, "webkit_find_controller_search_previous")
		purego.RegisterLibFunc(&webkitFindControllerSearchFinish, webkit, "webkit_find_controller_search_finish")
		purego.RegisterLibFunc(&webkitURIRequestGetURI, webkit, "webkit_uri_request_get_uri")
		purego.RegisterLibFunc(&webkitPolicyErrorQuark, webkit, "webkit_policy_error_quark")

		newCallbacks()
	})
	return initErr
}

// newCallbacks creates the C-callable trampolines once: purego callbacks are
// a fixed pool that is never freed.
func newCallbacks() {
	dispatchSourceFn = purego.NewCallback(func(data uintptr) uintptr {
		dispatchMu.Lock()
		f := dispatchMap[data]
		delete(dispatchMap, data)
		dispatchMu.Unlock()
		if f != nil {
			f()
		}
		return gSourceRemove
	})
	messageHandlerFn = purego.NewCallback(func(manager, jsResult, userData uintptr) uintptr {
		w := lookupEngine(userData)
		if w != nil {
			w.onMessage(jsResultToString(jsResult))
		}
		return 0
	})
	loadChangedFn = purego.NewCallback(func(webview, event, userData uintptr) uintptr {
		w := lookupEngine(userData)
		if w == nil {
			return 0
		}
		switch event {
		case webkitLoadStarted:
			w.loadStarted()
			callURL(w.onNavigationStart, cstr(webkitWebViewGetURI(w.webview)))
		case webkitLoadCommitted:
			w.loadCommitted(cstr(webkitWebViewGetURI(w.webview)))
			w.revealContent()
		case webkitLoadFinished:
			w.loadEnded()
			w.onLoadFinished()
		}
		return 0
	})
	// notify::uri(GObject*, GParamSpec*, gpointer).
	uriChangedFn = purego.NewCallback(func(webview, pspec, userData uintptr) uintptr {
		w := lookupEngine(userData)
		if w != nil {
			w.urlChanged(cstr(webkitWebViewGetURI(webview)), webkitWebViewIsLoading(webview))
		}
		return 0
	})
	// gboolean script-dialog(WebKitWebView*, WebKitScriptDialog*, gpointer):
	// TRUE, handled, keeps WebKitGTK's own dialog away.
	scriptDialogFn = purego.NewCallback(func(webview, dialog, userData uintptr) uintptr {
		w := lookupEngine(userData)
		if w == nil {
			return 0
		}
		d := ScriptDialog{Message: cstr(webkitScriptDialogGetMessage(dialog))}
		switch webkitScriptDialogGetDialogType(dialog) {
		case webkitScriptDialogAlert:
			d.Kind = ScriptAlert
			callScriptDialog(w.onScriptDialog, d)
		case webkitScriptDialogConfirm:
			d.Kind = ScriptConfirm
			ok, _ := callScriptDialog(w.onScriptDialog, d)
			webkitScriptDialogConfirmSetConfirmed(dialog, ok)
		case webkitScriptDialogPrompt:
			d.Kind = ScriptPrompt
			d.Text = cstr(webkitScriptDialogPromptGetDefaultText(dialog))
			ok, text := callScriptDialog(w.onScriptDialog, d)
			if ok { // unset, prompt() returns null
				webkitScriptDialogPromptSetText(dialog, text)
			}
		default: // before unload: leave, as macOS does without asking
			webkitScriptDialogConfirmSetConfirmed(dialog, true)
		}
		return 1
	})
	loadFailedFn = purego.NewCallback(func(webview, event, failingURI, gerr, userData uintptr) uintptr {
		w := lookupEngine(userData)
		if w != nil {
			w.onLoadFailed(cstr(failingURI), gerr)
		}
		// TRUE: handled. The default loads WebKitGTK's error page, which would
		// report as a finished navigation and cancel any navigation the
		// handler just started; macOS shows no error page either.
		return 1
	})
	loadTLSFailedFn = purego.NewCallback(func(webview, failingURI, cert, flags, userData uintptr) uintptr {
		w := lookupEngine(userData)
		if w != nil {
			w.tlsFailed = true
		}
		return 0 // FALSE: refuse the certificate; WebKit then emits load-failed
	})
	// GtkWidget* create(WebKitWebView*, WebKitNavigationAction*, gpointer):
	// returning NULL creates no web view; the request goes to OnNewWindow.
	createFn = purego.NewCallback(func(webview, action, userData uintptr) uintptr {
		w := lookupEngine(userData)
		if w != nil {
			uri := cstr(webkitURIRequestGetURI(webkitNavigationActionGetRequest(action)))
			callURL(w.onNewWindow, uri)
		}
		return 0
	})
	// found-text(WebKitFindController*, guint match_count, gpointer) and
	// failed-to-find-text(WebKitFindController*, gpointer).
	foundTextFn = purego.NewCallback(func(fc, count, userData uintptr) uintptr {
		w := lookupEngine(userData)
		if w != nil {
			w.findEnded(true)
		}
		return 0
	})
	notFoundTextFn = purego.NewCallback(func(fc, userData uintptr) uintptr {
		w := lookupEngine(userData)
		if w != nil {
			w.findEnded(false)
		}
		return 0
	})
	// download-started(source, WebKitDownload*, gpointer)
	downloadStartFn = purego.NewCallback(func(source, dl, userData uintptr) uintptr {
		downloadStarted(dl)
		return 0
	})
	// gboolean decide-destination(WebKitDownload*, gchar *suggested, gpointer)
	downloadDestFn = purego.NewCallback(func(dl, suggested, userData uintptr) uintptr {
		decideDestination(dl, cstr(suggested))
		return 1 // handled: destination set, or the download cancelled
	})
	// failed(WebKitDownload*, GError*, gpointer); finished follows it.
	downloadFailFn = purego.NewCallback(func(dl, gerr, userData uintptr) uintptr {
		downloadFailed(dl, gerr)
		return 0
	})
	downloadDoneFn = purego.NewCallback(func(dl, userData uintptr) uintptr {
		downloadFinished(dl)
		return 0
	})
	windowDestroyFn = purego.NewCallback(func(widget, userData uintptr) uintptr {
		w := lookupEngine(userData)
		if w != nil {
			w.onWindowDestroy()
		}
		return 0
	})
}

// jsResultToString turns the script-message callback's second argument into a
// Go string. On GTK4 it is a JSCValue* directly; on GTK3 it is a
// WebKitJavascriptResult* that must be unwrapped first.
func jsResultToString(arg uintptr) string {
	value := arg
	if !gtk4 {
		value = webkitJavascriptResultGetJSValue(arg)
	}
	cs := jscValueToString(value)
	s := cstr(cs)
	if cs != 0 {
		gFree(cs)
	}
	return s
}

// gtkInit, gtkNewWindow and registerScriptHandler hide the GTK3/GTK4 call-arity
// differences.
func gtkInit() bool {
	// GTK4 names the window (X11 WM_CLASS, Wayland app_id) only after the
	// program name, and gtk_init without argv leaves it unset: the desktop
	// could not match the window to the app's .desktop file or icon.
	if gGetPrgname() == 0 {
		gSetPrgname(filepath.Base(os.Args[0]))
	}
	if gtk4 {
		return gtkInitCheck0()
	}
	return gtkInitCheck(0, 0)
}

func gtkNewWindow() uintptr {
	if gtk4 {
		return gtkWindowNew0()
	}
	return gtkWindowNew(gtkWindowToplevel)
}

func registerScriptHandler(manager uintptr, name string) {
	if gtk4 {
		webkitRegisterHandler3(manager, name, 0) // default script world
		return
	}
	webkitUserContentManagerRegisterHandler(manager, name)
}

func cstr(p uintptr) string {
	if p == 0 {
		return ""
	}
	ptr := *(*unsafe.Pointer)(unsafe.Pointer(&p))
	var n int
	for *(*byte)(unsafe.Add(ptr, n)) != 0 {
		n++
	}
	return string(unsafe.Slice((*byte)(ptr), n))
}

// --- instance + dispatch registries ----------------------------------------

var (
	regMu     sync.Mutex
	registry  = map[uintptr]*webview{}
	engineSeq uintptr

	dispatchMu  sync.Mutex
	dispatchMap = map[uintptr]func(){}
	dispatchSeq uintptr
)

func registerEngine(w *webview) uintptr {
	regMu.Lock()
	engineSeq++
	id := engineSeq
	registry[id] = w
	regMu.Unlock()
	return id
}

func unregisterEngine(id uintptr) {
	regMu.Lock()
	delete(registry, id)
	regMu.Unlock()
}

func lookupEngine(id uintptr) *webview {
	regMu.Lock()
	defer regMu.Unlock()
	return registry[id]
}

func dispatchMain(f func()) {
	dispatchMu.Lock()
	dispatchSeq++
	id := dispatchSeq
	dispatchMap[id] = f
	dispatchMu.Unlock()
	gIdleAddFull(gPriorityHighIdle, dispatchSourceFn, id, 0)
}

// --- webview ---------------------------------------------------------------

// webview is the Linux implementation of the WebView interface.
type webview struct {
	id         uintptr
	window     uintptr
	webview    uintptr
	manager    uintptr
	ownsWindow bool
	noBridge   bool
	// hidden: see Options.Hidden.
	hidden bool
	// noThrottling: see Options.DisableThrottling.
	noThrottling bool
	// contentHidden is true while HideUntilLoaded holds the web view back.
	contentHidden bool
	// overlay holds the web view and, while it is held back, spinner.
	overlay, spinner uintptr
	onNavigation     func(NavigationEvent)
	// onNavigationStart: see Options.OnNavigationStart.
	onNavigationStart func(string)
	onURLChange       func(string)
	committed         bool   // see loadStarted
	pageURL           string // see loadStarted
	onContentShown    func()
	onMediaCapture    func(origin string, camera, microphone bool) bool
	onScriptDialog    func(ScriptDialog) (bool, string)
	navGestures       bool
	wantSandbox       bool // see Options.SandboxWebContent
	onNewWindow       func(string)
	onClose           func()
	// loadFailed marks the load-failed that WebKitGTK follows with FINISHED,
	// so that navigation is reported once, as a failure.
	loadFailed bool
	// tlsFailed is set by load-failed-with-tls-errors, which precedes the
	// load-failed it qualifies.
	tlsFailed bool

	findController uintptr // connected on first Find

	// ephemeral is the in-memory WebKitWebContext (4.x) or WebKitNetworkSession
	// (6.0) of an Options.Ephemeral web view, released after it.
	ephemeral     uintptr
	wantEphemeral bool

	onDownload    func(string) string
	onDownloadEnd func(string, error)
	downloads     map[uintptr]*download // GTK thread only
	findText      string
	findDone      func(bool)

	stopRunLoop bool
	// isAttached is true once the web view is in its window (windowShow).
	isAttached bool
	isSizeSet  bool

	mu             sync.Mutex
	bindings       map[string]func(id, req string) (any, error)
	userScriptSrcs []string
	schemeHandlers map[string]SchemeHandler
}

// serveScheme looks up the handler for a scheme and invokes it (nil if none).
func (w *webview) serveScheme(scheme, url string) *SchemeResponse {
	w.mu.Lock()
	h := w.schemeHandlers[scheme]
	w.mu.Unlock()
	if h == nil {
		return nil
	}
	return callSchemeHandler(h, &SchemeRequest{URL: url})
}

// registerSchemes wires each SchemeHandler onto the web view's WebKitWebContext
// and marks the scheme as a secure context. Called before the first Navigate.
// It returns an error when a requested scheme cannot be registered (a missing
// library, handle, or symbol), rather than silently leaving the scheme
// unregistered so app:// pages fail to load with no diagnostic anywhere.
func (w *webview) registerSchemes() error {
	if len(w.schemeHandlers) == 0 {
		return nil
	}
	if w.webview == 0 {
		return errors.New("webview: register schemes: web view not created")
	}
	webkitSonames := []string{"libwebkit2gtk-4.1.so.0", "libwebkit2gtk-4.0.so.37"}
	if gtk4 {
		webkitSonames = []string{"libwebkitgtk-6.0.so.4"}
	}
	webkit, err := openFirst(webkitSonames...)
	if err != nil {
		return fmt.Errorf("webview: register schemes: load webkit: %w", err)
	}
	gio, err := openFirst("libgio-2.0.so.0")
	if err != nil {
		return fmt.Errorf("webview: register schemes: load gio: %w", err)
	}
	gobject, err := openFirst("libgobject-2.0.so.0")
	if err != nil {
		return fmt.Errorf("webview: register schemes: load gobject: %w", err)
	}
	gFreeAddr, err := purego.Dlsym(glibLib, "g_free")
	if err != nil {
		return fmt.Errorf("webview: register schemes: resolve g_free: %w", err)
	}
	// g_memdup2 (gsize length) only exists on GLib >= 2.68; on older GLib
	// (Debian 11, Ubuntu 20.04) fall back to g_memdup (guint length). Resolve
	// with Dlsym, not RegisterLibFunc, which panics when a symbol is absent.
	memdup, err := resolveMemdup(glibLib)
	if err != nil {
		return fmt.Errorf("webview: register schemes: %w", err)
	}

	var (
		getContext               func(uintptr) uintptr
		registerScheme           func(ctx uintptr, scheme string, cb, data, notify uintptr)
		getSecurityManager       func(uintptr) uintptr
		registerAsSecure         func(sm uintptr, scheme string)
		requestGetURI            func(uintptr) uintptr
		requestGetWebView        func(uintptr) uintptr
		requestGetScheme         func(uintptr) uintptr
		schemeRequestFinish      func(req, stream uintptr, streamLen int64, contentType string)
		schemeRequestFinishError func(req, err uintptr)
		memInputStreamNew        func(data unsafe.Pointer, length int, destroy uintptr) uintptr
		gObjectUnref             func(uintptr)
		newErrorLiteral          func(domain uint32, code int32, message string) uintptr
		freeError                func(err uintptr)
		ioErrorQuark             func() uint32
	)
	purego.RegisterLibFunc(&getContext, webkit, "webkit_web_view_get_context")
	purego.RegisterLibFunc(&registerScheme, webkit, "webkit_web_context_register_uri_scheme")
	purego.RegisterLibFunc(&getSecurityManager, webkit, "webkit_web_context_get_security_manager")
	purego.RegisterLibFunc(&registerAsSecure, webkit, "webkit_security_manager_register_uri_scheme_as_secure")
	purego.RegisterLibFunc(&requestGetURI, webkit, "webkit_uri_scheme_request_get_uri")
	purego.RegisterLibFunc(&requestGetWebView, webkit, "webkit_uri_scheme_request_get_web_view")
	purego.RegisterLibFunc(&requestGetScheme, webkit, "webkit_uri_scheme_request_get_scheme")
	purego.RegisterLibFunc(&schemeRequestFinish, webkit, "webkit_uri_scheme_request_finish")
	purego.RegisterLibFunc(&schemeRequestFinishError, webkit, "webkit_uri_scheme_request_finish_error")
	purego.RegisterLibFunc(&memInputStreamNew, gio, "g_memory_input_stream_new_from_data")
	purego.RegisterLibFunc(&gObjectUnref, gobject, "g_object_unref")
	purego.RegisterLibFunc(&newErrorLiteral, glibLib, "g_error_new_literal")
	purego.RegisterLibFunc(&freeError, glibLib, "g_error_free")
	purego.RegisterLibFunc(&ioErrorQuark, gio, "g_io_error_quark")

	ctx := getContext(w.webview)
	if ctx == 0 {
		return errors.New("webview: register schemes: web context is nil")
	}
	sm := getSecurityManager(ctx)
	if sm == 0 {
		return errors.New("webview: register schemes: security manager is nil")
	}

	// void (*WebKitURISchemeRequestCallback)(WebKitURISchemeRequest*, gpointer).
	// A scheme lives on the shared default WebKitWebContext and can be
	// registered only once per process, so user_data cannot name the webview:
	// the request's own web view does. Created once: purego callbacks are a
	// fixed, never-freed pool.
	schemeCBOnce.Do(func() {
		schemeCB = purego.NewCallback(func(request uintptr, data uintptr) uintptr {
			url := cstr(requestGetURI(request))
			scheme := cstr(requestGetScheme(request))
			var resp *SchemeResponse
			eng := engineForWebView(requestGetWebView(request))
			if eng != nil {
				resp = eng.serveScheme(scheme, url)
			}
			if resp == nil {
				// A nil response means "not found": finish with an error so the load
				// fails, matching macOS (didFailWithError:) and Windows (default 404)
				// instead of delivering a successful empty document.
				const gIOErrorNotFound = 1 // G_IO_ERROR_NOT_FOUND
				gerr := newErrorLiteral(ioErrorQuark(), gIOErrorNotFound, "resource not found")
				schemeRequestFinishError(request, gerr)
				freeError(gerr) // finish_error copies it; we own our reference
				return 0
			}
			body, mime := resp.Body, schemeMIME(resp)
			// Copy into glib-owned memory freed by g_free once the stream is done, so
			// the bytes outlive this callback (the stream is read asynchronously).
			var dataPtr unsafe.Pointer
			if len(body) > 0 {
				dataPtr = memdup(unsafe.Pointer(&body[0]), len(body)) // #nosec G103 -- copied into glib memory, freed by g_free
			}
			stream := memInputStreamNew(dataPtr, len(body), uintptr(gFreeAddr))
			schemeRequestFinish(request, stream, int64(len(body)), mime)
			gObjectUnref(stream)
			return 0
		})
	})
	for scheme := range w.schemeHandlers {
		key := contextScheme{ctx, scheme}
		if schemesRegistered[key] {
			continue
		}
		schemesRegistered[key] = true
		registerScheme(ctx, scheme, schemeCB, 0, 0)
		registerAsSecure(sm, scheme)
	}
	return nil
}

var (
	schemeCBOnce sync.Once
	schemeCB     uintptr
	// schemesRegistered is touched only on the GTK thread. A scheme lives on a
	// WebKitWebContext: the shared default one, or an ephemeral web view's own.
	schemesRegistered = map[contextScheme]bool{}
)

type contextScheme struct {
	ctx    uintptr
	scheme string
}

func engineForWebView(p uintptr) *webview {
	if p == 0 {
		return nil
	}
	regMu.Lock()
	defer regMu.Unlock()
	for _, w := range registry {
		if w.webview == p {
			return w
		}
	}
	return nil
}

// resolveMemdup returns a "copy into glib-owned memory" function, preferring
// g_memdup2 (GLib >= 2.68, gsize length) and falling back to g_memdup (older
// GLib, guint length) so custom schemes still work on Debian 11 / Ubuntu 20.04.
// The copy is freed with g_free once the input stream has been read. Dlsym is
// used instead of RegisterLibFunc because the latter panics on a missing symbol
// and g_memdup2 legitimately is absent on older systems.
func resolveMemdup(glib uintptr) (func(mem unsafe.Pointer, size int) unsafe.Pointer, error) {
	addr, err := purego.Dlsym(glib, "g_memdup2")
	if err == nil && addr != 0 {
		var f func(mem unsafe.Pointer, size uint64) unsafe.Pointer
		purego.RegisterFunc(&f, addr)
		return func(mem unsafe.Pointer, size int) unsafe.Pointer { return f(mem, uint64(size)) }, nil
	}
	addr, err = purego.Dlsym(glib, "g_memdup")
	if err == nil && addr != 0 {
		var f func(mem unsafe.Pointer, size uint32) unsafe.Pointer
		purego.RegisterFunc(&f, addr)
		return func(mem unsafe.Pointer, size int) unsafe.Pointer { return f(mem, uint32(size)) }, nil
	}
	return nil, errors.New("neither g_memdup2 nor g_memdup is available")
}

// New creates a new window and a web view.
func New(debug bool) (WebView, error) { return NewWindow(debug, nil) }

// NewWindow creates a web view. If window is non-nil it must point to an
// existing GtkWindow to embed into; otherwise a new window is created.
//
// The first successful call pins the calling goroutine to its OS thread.
func NewWindow(debug bool, window unsafe.Pointer) (WebView, error) {
	return NewWithOptions(Options{Debug: debug, Window: window})
}

// NewWithOptions creates a web view configured by opts, including any custom
// SchemeHandlers (registered on the web view's context and marked as secure).
func NewWithOptions(opts Options) (WebView, error) {
	err := checkHidden(&opts)
	if err != nil {
		return nil, err
	}
	err = ensureInitPreferring(opts.Hidden && opts.DisableThrottling)
	if err != nil {
		return nil, err
	}
	uiThreadOnce.Do(func() {
		runtime.LockOSThread()
		uiThreadID = syscall.Gettid()
	})

	w := &webview{
		ownsWindow:        true,
		bindings:          map[string]func(id, req string) (any, error){},
		schemeHandlers:    opts.SchemeHandlers,
		noBridge:          opts.NoBridge,
		hidden:            opts.Hidden,
		noThrottling:      opts.DisableThrottling,
		contentHidden:     opts.HideUntilLoaded,
		onNavigation:      opts.OnNavigation,
		onNavigationStart: opts.OnNavigationStart,
		onURLChange:       opts.OnURLChange,
		onContentShown:    opts.OnContentShown,
		onMediaCapture:    opts.OnMediaCapture,
		onScriptDialog:    opts.OnScriptDialog,
		navGestures:       opts.NavigationGestures,
		wantSandbox:       opts.SandboxWebContent,
		onNewWindow:       opts.OnNewWindow,
		onClose:           opts.OnClose,
		onDownload:        opts.OnDownload,
		onDownloadEnd:     opts.OnDownloadDone,
		downloads:         map[uintptr]*download{},
		wantEphemeral:     opts.Ephemeral,
	}
	w.id = registerEngine(w)
	err = w.windowInit(uintptr(opts.Window))
	if err != nil {
		unregisterEngine(w.id)
		return nil, err
	}
	err = w.registerSchemes()
	if err != nil {
		w.Destroy()
		return nil, err
	}
	w.windowSettings(opts.Debug)
	if w.ownsWindow {
		// Apply a default size (which also shows the window) unless the caller
		// sets one first, mirroring the macOS backend and webview's
		// dispatch_size_default. Without this, New()->Navigate()->Run() with no
		// SetSize would leave the window unrealized.
		dispatchMain(func() {
			if !w.isSizeSet {
				w.SetSize(defaultWidth, defaultHeight, HintNone)
			}
		})
	}
	return w, nil
}

func (w *webview) windowInit(window uintptr) error {
	if window != 0 {
		w.window = window
		w.ownsWindow = false
	} else {
		// gtk_init_check returns false (rather than aborting) when the windowing
		// system cannot be initialized, e.g. no display. Surface that as an error
		// from NewWindow instead of panicking.
		if !gtkInit() {
			return errors.New("webview: gtk_init_check failed (no display?)")
		}
		syncColorScheme()
		if w.unthrottledHidden() {
			w.window = newUnthrottledHiddenWindow()
		} else {
			w.window = gtkNewWindow()
		}
		gSignalConnectData(w.window, "destroy", windowDestroyFn, w.id, 0, 0)
	}

	sandbox := w.wantSandbox && sandboxAvailable()
	if w.wantEphemeral {
		w.webview, w.ephemeral = webkitWebViewNewEphemeral(sandbox)
	} else {
		if sandbox {
			// Before the context starts any page process; later calls on a
			// context already in use would be refused.
			sandboxDefaultOnce.Do(func() { webkitWebContextSetSandboxEnabled(webkitWebContextGetDefault(), true) })
		}
		w.webview = webkitWebViewNew()
	}
	gObjectRefSink(w.webview)
	w.manager = webkitWebViewGetUserContentManager(w.webview)
	if w.contentHidden || w.onNavigation != nil || w.onNavigationStart != nil || w.onURLChange != nil {
		gSignalConnectData(w.webview, "load-changed", loadChangedFn, w.id, 0, 0)
	}
	if w.onURLChange != nil {
		gSignalConnectData(w.webview, "notify::uri", uriChangedFn, w.id, 0, 0)
	}
	if w.onScriptDialog != nil {
		gSignalConnectData(w.webview, "script-dialog", scriptDialogFn, w.id, 0, 0)
	}
	if w.onNewWindow != nil {
		gSignalConnectData(w.webview, "create", createFn, w.id, 0, 0)
	}
	watchDownloads(w.webview)
	persistCookies(w.webview)
	gSignalConnectData(w.webview, "permission-request", permissionRequestFn, w.id, 0, 0)
	if w.onNavigation != nil {
		gSignalConnectData(w.webview, "load-failed", loadFailedFn, w.id, 0, 0)
		gSignalConnectData(w.webview, "load-failed-with-tls-errors", loadTLSFailedFn, w.id, 0, 0)
	}

	if w.noBridge {
		return nil
	}
	gSignalConnectData(w.manager, "script-message-received::__webview__",
		messageHandlerFn, w.id, 0, 0)
	registerScriptHandler(w.manager, "__webview__")

	w.pushUserScript(createInitScript(bridgePostFn))
	return nil
}

func (w *webview) windowSettings(debug bool) {
	settings := webkitWebViewGetSettings(w.webview)
	// Handy for an app's own pages; a page the app does not control
	// (NoBridge) must not read or write the clipboard on its own, which is
	// also WKWebView's default on macOS.
	webkitSettingsSetJavascriptCanAccessClipboard(settings, !w.noBridge)
	// The default already, set so both engines give the same guarantee:
	// popups only from a user gesture.
	webkitSettingsSetJavascriptCanOpenWindows(settings, false)
	w.mediaSettings(settings)
	if w.navGestures && webkitSettingsSetEnableBackForwardGestures != nil {
		webkitSettingsSetEnableBackForwardGestures(settings, true)
	}
	if w.noThrottling {
		disableThrottling(settings)
	}
	if debug {
		webkitSettingsSetEnableWriteConsoleToStdout(settings, true)
		webkitSettingsSetEnableDeveloperExtras(settings, true)
	}
}

func (w *webview) onWindowDestroy() {
	// Closed via the OS: reclaim the engine registry entry so the webview is not
	// pinned when Destroy() is never called. unregisterEngine is idempotent, so a
	// later Destroy() is fine; signal callbacks resolve to nil and no-op.
	unregisterEngine(w.id)
	w.window = 0
	w.overlay, w.spinner = 0, 0 // destroyed with the window
	dispatchMain(func() { w.stopRunLoop = true })
	callClose(w.onClose)
}

func (w *webview) Run() {
	w.stopRunLoop = false
	for !w.stopRunLoop {
		gMainContextIteration(0, true)
	}
}

func (w *webview) Terminate() {
	dispatchMain(func() { w.stopRunLoop = true })
}

func (w *webview) Dispatch(f func()) { dispatchMain(f) }

func (w *webview) Window() unsafe.Pointer {
	p := w.window
	return *(*unsafe.Pointer)(unsafe.Pointer(&p))
}

func (w *webview) Destroy() {
	if w.window != 0 && w.ownsWindow {
		// g_signal_handlers_disconnect_by_data is a macro -> _disconnect_matched.
		gSignalHandlersDisconnectMatched(w.window, gSignalMatchData, 0, 0, 0, 0, w.id)
		gtkWindowClose(w.window)
		w.window = 0
	}
	if w.webview != 0 {
		// Disconnect the manager's script-message handler (matched by data = w.id)
		// before the manager is freed with the web view.
		if w.manager != 0 {
			gSignalHandlersDisconnectMatched(w.manager, gSignalMatchData, 0, 0, 0, 0, w.id)
			w.manager = 0
		}
		gObjectUnref(w.webview)
		w.webview = 0
		w.overlay, w.spinner = 0, 0
	}
	if w.ephemeral != 0 {
		gObjectUnref(w.ephemeral)
		w.ephemeral = 0
	}
	unregisterEngine(w.id)
	if w.ownsWindow {
		done := false
		dispatchMain(func() { done = true })
		for i := 0; i < 10000 && !done; i++ {
			gMainContextIteration(0, true)
		}
	}
}

func (w *webview) SetTitle(title string) { gtkWindowSetTitle(w.window, title) }

func (w *webview) SetSize(width, height int, hint Hint) {
	gtkWindowSetResizable(w.window, hint != HintFixed)
	switch hint {
	case HintMin:
		gtkWidgetSetSizeRequest(w.window, width, height)
	case HintMax:
		if !gtk4 { // gtk_window_set_geometry_hints is GTK3/X11-only
			g := gdkGeometry{MaxWidth: int32(width), MaxHeight: int32(height)}
			gtkWindowSetGeometryHints(w.window, 0, &g, gdkHintMaxSize)
		}
	default: // HintNone, HintFixed
		if gtk4 {
			gtkWindowSetDefaultSize(w.window, width, height)
		} else {
			gtkWindowResize(w.window, width, height)
		}
	}
	if w.unthrottledHidden() {
		// An offscreen window ignores gtk_window_resize and the default size,
		// and an undecorated transparent one may be shrunk to its content, so
		// pin the size outright: it is the page's viewport.
		gtkWidgetSetSizeRequest(w.window, width, height)
	}
	w.isSizeSet = true
	w.windowShow()
}

func (w *webview) Navigate(url string) {
	if url == "" {
		url = "about:blank"
	}
	w.loadStarted()
	webkitWebViewLoadURI(w.webview, url)
}

// WebKitFindOptions: CASE_INSENSITIVE | WRAP_AROUND, and BACKWARDS.
const (
	findOptions   = 1<<0 | 1<<4
	findBackwards = 1 << 3
	findMaxMatch  = 1000
)

func (w *webview) Find(text string, backwards bool, done func(bool)) {
	if w.webview == 0 {
		callFind(done, false)
		return
	}
	if w.findController == 0 {
		w.findController = webkitWebViewGetFindController(w.webview)
		gSignalConnectData(w.findController, "found-text", foundTextFn, w.id, 0, 0)
		gSignalConnectData(w.findController, "failed-to-find-text", notFoundTextFn, w.id, 0, 0)
	}
	if text == "" {
		webkitFindControllerSearchFinish(w.findController)
		w.findText = ""
		callFind(done, false)
		return
	}
	w.findDone = done
	switch {
	case text != w.findText:
		w.findText = text
		opts := uint32(findOptions)
		if backwards {
			opts |= findBackwards
		}
		webkitFindControllerSearch(w.findController, text, opts, findMaxMatch)
	case backwards:
		webkitFindControllerSearchPrev(w.findController)
	default:
		webkitFindControllerSearchNext(w.findController)
	}
}

func (w *webview) findEnded(found bool) {
	done := w.findDone
	w.findDone = nil
	callFind(done, found)
}

func (w *webview) SetZoom(factor float64) { webkitWebViewSetZoomLevel(w.webview, factor) }

func (w *webview) GoBack()    { webkitWebViewGoBack(w.webview) }
func (w *webview) GoForward() { webkitWebViewGoForward(w.webview) }
func (w *webview) Reload()    { webkitWebViewReload(w.webview) }
func (w *webview) Stop()      { webkitWebViewStopLoading(w.webview) }

func (w *webview) SetHtml(html string) {
	webkitWebViewLoadHTML(w.webview, html, 0)
}

func (w *webview) Init(js string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pushUserScript(js)
}

func (w *webview) Eval(js string) {
	if w.webview == 0 {
		return // web view destroyed (e.g. a late reply dispatched after Destroy).
	}
	if webkitWebViewGetURI(w.webview) == 0 {
		return // URI is null before content has begun loading.
	}
	if haveEvaluateJavascript {
		webkitWebViewEvaluateJavascript(w.webview, js, len(js), 0, 0, 0, 0, 0)
	} else {
		webkitWebViewRunJavascript(w.webview, js, 0, 0, 0)
	}
}

// unthrottledHidden reports whether this view is Hidden with
// DisableThrottling, and so lives in a window that is mapped but never on
// screen (see throttle_linux.go).
func (w *webview) unthrottledHidden() bool {
	return w.hidden && w.noThrottling && w.ownsWindow
}

// windowShow attaches the web view to its window and, unless hidden, presents
// the window. A hidden view with DisableThrottling has its window mapped
// without being presented.
func (w *webview) windowShow() {
	if w.isAttached {
		return
	}
	w.attachContent()
	switch {
	case w.unthrottledHidden():
		showUnthrottledHiddenWindow(w.window)
	case w.ownsWindow && !w.hidden:
		gtkWidgetGrabFocus(w.webview)
		if gtk4 {
			gtkWidgetSetVisible(w.window, true)
		} else {
			gtkWidgetShow(w.window)
		}
	}
	w.isAttached = true
}

// attachContent puts the web view (or the loading overlay holding it) in the
// window, without showing the window.
func (w *webview) attachContent() {
	child := w.webview
	if w.contentHidden {
		child = w.newLoadingOverlay()
	}
	if gtk4 {
		gtkWindowSetChild(w.window, child)
		gtkWidgetSetVisible(w.webview, !w.contentHidden)
	} else {
		gtkContainerAdd(w.window, child)
		if !w.contentHidden {
			gtkWidgetShow(w.webview)
		}
	}
}

func (w *webview) Focus() {
	if w.hidden || w.webview == 0 {
		return
	}
	// GtkWindow remembers its focus widget and restores it on re-activation, so
	// the first-show grab in windowShow already covers Alt-Tab; this is the
	// explicit, on-demand version.
	gtkWidgetGrabFocus(w.webview)
}

func (w *webview) Raise() {
	if w.hidden || w.window == 0 {
		return
	}
	// gtk_window_present raises the window and asks the window manager for
	// focus. What the WM actually grants is its business — some refuse focus
	// stealing and flash the taskbar entry instead, which is the right call on
	// a desktop the user configured that way.
	gtkWindowPresent(w.window)
}

func (w *webview) Bind(name string, f any) error {
	if w.noBridge {
		return ErrBridgeDisabled
	}
	wrapper, err := makeFuncWrapper(f)
	if err != nil {
		return err
	}
	w.mu.Lock()
	_, exists := w.bindings[name]
	if exists {
		w.mu.Unlock()
		return errors.New("function name already bound")
	}
	w.bindings[name] = wrapper
	w.rebuildScriptsLocked()
	w.mu.Unlock()
	w.Eval(fmt.Sprintf("if(window.__webview__){window.__webview__.onBind(%s)}", marshalJSON(name)))
	return nil
}

func (w *webview) Unbind(name string) error {
	if w.noBridge {
		return ErrBridgeDisabled
	}
	w.mu.Lock()
	_, exists := w.bindings[name]
	if !exists {
		w.mu.Unlock()
		return errors.New("function name not bound")
	}
	delete(w.bindings, name)
	w.rebuildScriptsLocked()
	w.mu.Unlock()
	w.Eval(fmt.Sprintf("if(window.__webview__){window.__webview__.onUnbind(%s)}", marshalJSON(name)))
	return nil
}

// --- user scripts + message routing ----------------------------------------

func (w *webview) pushUserScript(src string) {
	w.userScriptSrcs = append(w.userScriptSrcs, src)
	w.rebuildScriptsLocked()
}

func (w *webview) rebuildScriptsLocked() {
	if w.manager == 0 {
		return
	}
	webkitUserContentManagerRemoveAllScripts(w.manager)
	for _, src := range w.userScriptSrcs {
		addUserScript(w.manager, src)
	}
	addUserScript(w.manager, createBindScript(w.bindingNamesLocked()))
}

func (w *webview) bindingNamesLocked() []string {
	names := make([]string, 0, len(w.bindings))
	for n := range w.bindings {
		names = append(names, n)
	}
	return names
}

func addUserScript(manager uintptr, src string) {
	script := webkitUserScriptNew(src, injectTopFrame, injectAtDocumentStart, 0, 0)
	webkitUserContentManagerAddScript(manager, script)
	webkitUserScriptUnref(script)
}

func (w *webview) onMessage(body string) {
	var m struct {
		ID     string          `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	err := json.Unmarshal([]byte(body), &m)
	if err != nil {
		return
	}
	w.mu.Lock()
	fn := w.bindings[m.Method]
	w.mu.Unlock()
	if fn == nil {
		return
	}
	go func() {
		status, result := callAndMarshal(fn, m.ID, string(m.Params))
		w.resolve(m.ID, status, result)
	}()
}

func (w *webview) resolve(id string, status int, resultJSON string) {
	js := fmt.Sprintf("window.__webview__.onReply(%s, %d, %s)",
		marshalJSON(id), status, marshalJSON(resultJSON))
	dispatchMain(func() { w.Eval(js) })
}

// newLoadingOverlay puts the held-back web view under an overlay whose
// spinner shows after spinnerDelay, so a slow first page does not look like
// a window that is doing nothing.
func (w *webview) newLoadingOverlay() uintptr {
	w.overlay = gtkOverlayNew()
	w.spinner = gtkSpinnerNew()
	gtkWidgetSetSizeRequest(w.spinner, 32, 32)
	gtkWidgetSetHalign(w.spinner, gtkAlignCenter)
	gtkWidgetSetValign(w.spinner, gtkAlignCenter)
	gtkSpinnerStart(w.spinner)
	if gtk4 {
		gtkWidgetSetVisible(w.spinner, false)
		gtkOverlaySetChild(w.overlay, w.webview)
	} else {
		gtkContainerAdd(w.overlay, w.webview)
		gtkWidgetShow(w.overlay)
	}
	gtkOverlayAddOverlay(w.overlay, w.spinner)
	time.AfterFunc(spinnerDelay, func() { dispatchMain(w.showSpinner) })
	return w.overlay
}

func (w *webview) showSpinner() {
	if w.spinner == 0 {
		return
	}
	if gtk4 {
		gtkWidgetSetVisible(w.spinner, true)
		return
	}
	gtkWidgetShow(w.spinner)
}

// removeSpinner drops the spinner; the overlay stays, holding the web view.
func (w *webview) removeSpinner() {
	if w.spinner == 0 {
		return
	}
	if gtk4 {
		gtkOverlayRemoveOverlay(w.overlay, w.spinner)
	} else {
		gtkContainerRemove(w.overlay, w.spinner)
	}
	w.spinner = 0
}

// GTK_ALIGN_CENTER
const gtkAlignCenter = 3

// WEBKIT_LOAD_STARTED
// WebKitScriptDialogType; 3 is BEFORE_UNLOAD_CONFIRM.
const (
	webkitScriptDialogAlert   = 0
	webkitScriptDialogConfirm = 1
	webkitScriptDialogPrompt  = 2
)

const webkitLoadStarted = 0

// WEBKIT_LOAD_COMMITTED: WebKitGTK draws nothing between it and the page's
// first paint (the window background shows through), so a view held back by
// HideUntilLoaded can show here instead of waiting for every subresource.
const webkitLoadCommitted = 2

// WEBKIT_LOAD_FINISHED; WebKitGTK also emits it after load-failed, so it
// covers every way a navigation ends.
const webkitLoadFinished = 3

// revealContent shows a web view held back by HideUntilLoaded, once. It runs
// from the load-changed signal, so already on the GTK thread.
func (w *webview) revealContent() {
	if !w.contentHidden || w.webview == 0 {
		return
	}
	w.contentHidden = false
	w.removeSpinner()
	callShown(w.onContentShown)
	if !w.isAttached {
		return // windowShow will show it with the right visibility
	}
	if gtk4 {
		gtkWidgetSetVisible(w.webview, true)
	} else {
		gtkWidgetShow(w.webview)
	}
	gtkWidgetGrabFocus(w.webview)
}

func (w *webview) onLoadFinished() {
	w.revealContent()
	if w.loadFailed {
		w.loadFailed = false
		return
	}
	callNavigation(w.onNavigation, NavigationEvent{
		Kind: NavigationFinished,
		URL:  cstr(webkitWebViewGetURI(w.webview)),
	})
}

func (w *webview) onLoadFailed(uri string, gerr uintptr) {
	w.loadFailed = true
	tls := w.tlsFailed
	w.tlsFailed = false
	domain, code, msg := readGError(gerr)
	if isCancelled(domain, code) {
		return
	}
	callNavigation(w.onNavigation, NavigationEvent{
		Kind: NavigationFailed,
		URL:  uri,
		Err:  errors.New(msg),
		TLS:  tls,
	})
}

// WEBKIT_NETWORK_ERROR_CANCELLED (302): another navigation replaced this one.
// WEBKIT_POLICY_ERROR_FRAME_LOAD_INTERRUPTED_BY_POLICY_CHANGE (102): the
// response became a download, or a policy decision stopped it.
func isCancelled(domain uint32, code int32) bool {
	return domain == webkitNetworkErrorQuark() && code == 302 ||
		domain == webkitPolicyErrorQuark() && code == 102
}

// readGError reads struct { GQuark domain; gint code; gchar *message; }: the
// message pointer sits at offset 8 on 32- and 64-bit alike.
func readGError(gerr uintptr) (uint32, int32, string) {
	if gerr == 0 {
		return 0, 0, "load failed"
	}
	p := *(*unsafe.Pointer)(unsafe.Pointer(&gerr)) // #nosec G103 -- GError owned by WebKit for the signal's duration
	domain := *(*uint32)(p)
	code := *(*int32)(unsafe.Add(p, 4))        // #nosec G103 -- reads the code field
	msg := cstr(*(*uintptr)(unsafe.Add(p, 8))) // #nosec G103 -- reads the message pointer field
	return domain, code, msg
}

// --- downloads ---------------------------------------------------------------

func registerDownloadFuncs(webkit uintptr) {
	purego.RegisterLibFunc(&webkitDownloadGetWebView, webkit, "webkit_download_get_web_view")
	purego.RegisterLibFunc(&webkitDownloadCancel, webkit, "webkit_download_cancel")
	purego.RegisterLibFunc(&webkitDownloadSetDestination, webkit, "webkit_download_set_destination")
	purego.RegisterLibFunc(&webkitDownloadSetAllowOverwrite, webkit, "webkit_download_set_allow_overwrite")
	source, session := "webkit_web_view_get_context", "webkit_web_context"
	if gtk4 {
		source, session = "webkit_web_view_get_network_session", "webkit_network_session"
	}
	purego.RegisterLibFunc(&webkitWebViewGetSession, webkit, source)
	purego.RegisterLibFunc(&webkitSessionGetDataManager, webkit, session+"_get_website_data_manager")
	purego.RegisterLibFunc(&webkitSessionGetCookieManager, webkit, session+"_get_cookie_manager")
	purego.RegisterLibFunc(&webkitDataManagerGetBaseDataDir, webkit, "webkit_website_data_manager_get_base_data_directory")
	purego.RegisterLibFunc(&webkitCookieManagerSetPersistent, webkit, "webkit_cookie_manager_set_persistent_storage")
	addr, err := purego.Dlsym(webkit, "webkit_website_data_manager_get_local_storage_directory")
	if err == nil && addr != 0 {
		purego.RegisterFunc(&webkitDataManagerGetLocalStorage, addr)
	}
}

type download struct {
	path string
	err  error
}

// downloadsWatched: downloads come from the WebKitWebContext (4.x) or
// WebKitNetworkSession (6.0) -- the shared default one, or an ephemeral web
// view's own -- so the signal is connected once per source and each download
// finds its web view. GTK thread only.
var downloadsWatched = map[uintptr]bool{}

func watchDownloads(webview uintptr) {
	source := webkitWebViewGetSession(webview)
	if downloadsWatched[source] {
		return
	}
	downloadsWatched[source] = true
	gSignalConnectData(source, "download-started", downloadStartFn, 0, 0, 0)
}

// downloadStarted cancels any download no OnDownload will place: WebKitGTK
// would otherwise save it to the Downloads folder without asking.
func downloadStarted(dl uintptr) {
	w := engineForWebView(webkitDownloadGetWebView(dl))
	if w == nil || w.onDownload == nil {
		webkitDownloadCancel(dl)
		return
	}
	gSignalConnectData(dl, "decide-destination", downloadDestFn, 0, 0, 0)
	gSignalConnectData(dl, "failed", downloadFailFn, 0, 0, 0)
	gSignalConnectData(dl, "finished", downloadDoneFn, 0, 0, 0)
}

func decideDestination(dl uintptr, suggested string) {
	w := engineForWebView(webkitDownloadGetWebView(dl))
	path := ""
	if w != nil {
		path = callDownload(w.onDownload, suggested)
	}
	if path == "" {
		webkitDownloadCancel(dl)
		return
	}
	w.downloads[dl] = &download{path: path}
	// The user confirmed the path, overwrite included.
	webkitDownloadSetAllowOverwrite(dl, true)
	dest := path
	if !gtk4 { // WebKitGTK 4.x takes a file URI, 6.0 a path
		dest = (&url.URL{Scheme: "file", Path: path}).String()
	}
	webkitDownloadSetDestination(dl, dest)
}

func downloadFailed(dl, gerr uintptr) {
	w := engineForWebView(webkitDownloadGetWebView(dl))
	if w == nil || w.downloads[dl] == nil {
		return
	}
	_, _, msg := readGError(gerr)
	w.downloads[dl].err = errors.New(msg)
}

func downloadFinished(dl uintptr) {
	w := engineForWebView(webkitDownloadGetWebView(dl))
	if w == nil {
		return
	}
	d := w.downloads[dl]
	if d == nil {
		return // cancelled before it had a destination
	}
	delete(w.downloads, dl)
	callDownloadDone(w.onDownloadEnd, d.path, d.err)
}

func onUIThread() bool { return uiThreadID != 0 && syscall.Gettid() == uiThreadID }

// --- cookies -----------------------------------------------------------------

const webkitCookiePersistentStorageSQLite = 1

var cookiesPersisted = map[uintptr]bool{} // per session; GTK thread only

// persistCookies keeps cookies on disk beside the rest of the website data
// (local storage, cache) the engine already persists: WebKitGTK's cookie
// manager is memory-only until told otherwise, so without this every run
// starts logged out -- unlike macOS, where cookies persist by default. An
// ephemeral session has no base directory and stays in memory.
func persistCookies(webview uintptr) {
	session := webkitWebViewGetSession(webview)
	if cookiesPersisted[session] {
		return
	}
	cookiesPersisted[session] = true
	manager := webkitSessionGetDataManager(session)
	base := cstr(webkitDataManagerGetBaseDataDir(manager))
	// WebKitGTK 4.x's default manager has no base directory, only one per
	// kind (~/.local/share/<program>/localstorage): use that one's parent.
	if base == "" && webkitDataManagerGetLocalStorage != nil {
		ls := cstr(webkitDataManagerGetLocalStorage(manager))
		if ls != "" {
			base = filepath.Dir(ls)
		}
	}
	if base == "" {
		return
	}
	webkitCookieManagerSetPersistent(webkitSessionGetCookieManager(session),
		filepath.Join(base, "cookies.sqlite"), webkitCookiePersistentStorageSQLite)
}

// --- ephemeral web views -----------------------------------------------------

// registerEphemeralFuncs binds what an Options.Ephemeral web view needs: an
// in-memory WebKitWebContext on 4.x, an in-memory WebKitNetworkSession on
// 6.0 (where a web view takes its session as a construct property).
func registerEphemeralFuncs(webkit, gobject uintptr) {
	if gtk4 {
		var sessionNew func() uintptr
		var webViewType func() uintptr
		var objectNew func(typ uintptr, prop string, value uintptr, end uintptr) uintptr
		purego.RegisterLibFunc(&sessionNew, webkit, "webkit_network_session_new_ephemeral")
		purego.RegisterLibFunc(&webViewType, webkit, "webkit_web_view_get_type")
		purego.RegisterLibFunc(&objectNew, gobject, "g_object_new")
		webkitWebViewNewEphemeral = func(bool) (uintptr, uintptr) {
			session := sessionNew()
			return objectNew(webViewType(), "network-session", session, 0), session
		}
		return
	}
	var contextNew func() uintptr
	var webViewNewWithContext func(ctx uintptr) uintptr
	purego.RegisterLibFunc(&contextNew, webkit, "webkit_web_context_new_ephemeral")
	purego.RegisterLibFunc(&webViewNewWithContext, webkit, "webkit_web_view_new_with_context")
	webkitWebViewNewEphemeral = func(sandbox bool) (uintptr, uintptr) {
		ctx := contextNew()
		if sandbox {
			webkitWebContextSetSandboxEnabled(ctx, true)
		}
		return webViewNewWithContext(ctx), ctx
	}
}

var sandboxDefaultOnce sync.Once

// sandboxAvailable: WebKitGTK 4.1 can sandbox (6.0 always does, and has no
// switch) and bubblewrap is there to do it.
func sandboxAvailable() bool {
	if webkitWebContextSetSandboxEnabled == nil {
		return false
	}
	_, err := exec.LookPath("bwrap")
	return err == nil
}
