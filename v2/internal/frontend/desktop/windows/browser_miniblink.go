//go:build windows && miniblink
// +build windows,miniblink

package windows

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"github.com/wailsapp/wails/v2/internal/frontend/desktop/windows/win32"
	"github.com/wailsapp/wails/v2/internal/frontend/desktop/windows/winc/w32"
	"github.com/wailsapp/wails/v2/pkg/assetserver"
	"github.com/wailsapp/wails/v2/pkg/assetserver/webview"
	"github.com/wailsapp/wails/v2/pkg/options"
	w "golang.org/x/sys/windows"
)

const miniblinkIPC = `(function(){window.external=window.external||{};window.external.invoke=function(message){window.mbQuery(0,message,function(){})};window.WailsInvoke=function(message){window.mbQuery(0,message,function(){})};})();`

const miniblinkBindingsIPC = `;(function(){
var bindings=%s;
window.wailsbindings=window.wailsbindings||bindings;
function makeCallbackID(name, callbacks){
	var id;
	do {
		id=name+"-"+Math.floor(Math.random()*9007199254740991);
	} while (callbacks[id]);
	return id;
}
function call(name,args,timeout){
	return new Promise(function(resolve,reject){
		var wails=window.wails;
		var callbacks=wails&&wails.callbacks;
		if(!callbacks){
			reject(new Error("Wails runtime is not ready"));
			return;
		}
		var callbackID=makeCallbackID(name, callbacks);
		var timeoutHandle;
		if(timeout>0){
			timeoutHandle=setTimeout(function(){
				delete callbacks[callbackID];
				reject(Error("Call to "+name+" timed out. Request ID: "+callbackID));
			}, timeout);
		}
		callbacks[callbackID]={timeoutHandle:timeoutHandle,reject:reject,resolve:resolve};
		try{
			window.WailsInvoke("C"+JSON.stringify({name:name,args:args,callbackID:callbackID}));
		}catch(e){
			delete callbacks[callbackID];
			reject(e);
		}
	});
}
function install(bindingsMap){
	try {
		bindingsMap=JSON.parse(bindingsMap);
	} catch(e) {
		console.error(e);
		return;
	}
	window.go=window.go||{};
	Object.keys(bindingsMap).forEach(function(packageName){
		window.go[packageName]=window.go[packageName]||{};
		Object.keys(bindingsMap[packageName]).forEach(function(structName){
			window.go[packageName][structName]=window.go[packageName][structName]||{};
			Object.keys(bindingsMap[packageName][structName]).forEach(function(methodName){
				window.go[packageName][structName][methodName]=(function(){
					var timeout=0;
					function dynamic(){
						var args=[].slice.call(arguments);
						return call([packageName,structName,methodName].join("."),args,timeout);
					}
					dynamic.setTimeout=function(newTimeout){timeout=newTimeout;};
					dynamic.getTimeout=function(){return timeout;};
					return dynamic;
				})();
			});
		});
	});
}
window.__wailsMiniblinkSetBindings=install;
if(window.wails&&window.wails.SetBindings){
	window.wails.SetBindings(bindings);
}else if(window.wails){
	install(bindings);
}
})();`

const mbWindowTypeControl = 2

const (
	mbLevelLog          = 1
	mbLevelWarning      = 2
	mbLevelError        = 3
	mbLevelDebug        = 4
	mbLevelInfo         = 5
	mbLevelRevokedError = 6
)

const (
	mbDownloadOptCancel = 0
)

type miniblinkBackend struct {
	frontend *Frontend
	mb       *miniblinkLibrary
	webview  uintptr
	padding  browserPadding
	ready    bool

	runtimeReady bool
	pendingEval  []string
	mu           sync.Mutex
}

var (
	miniblinkBackends              sync.Map
	miniblinkOnJsQueryCallback     = w.NewCallback(miniblinkOnJsQuery)
	miniblinkDocumentReadyCallback = w.NewCallback(miniblinkOnDocumentReady)
	miniblinkLoadURLBeginCallback  = w.NewCallback(miniblinkOnLoadUrlBegin)
	miniblinkConsoleCallback       = w.NewCallback(miniblinkOnConsole)
	miniblinkDownloadCallback      = w.NewCallback(miniblinkOnDownloadInBlinkThread)
)

func newBrowserBackend(f *Frontend) browserBackend {
	return &miniblinkBackend{
		frontend: f,
	}
}

func (b *miniblinkBackend) Setup() error {
	if b.frontend.assets != nil {
		b.frontend.assets.ExpectedWebViewHost = b.frontend.startURL.Host
		b.frontend.assets.UseDesktopIPC(func(*http.Request) []byte {
			return []byte(b.ipcScript())
		})
	}

	library, err := loadMiniblinkLibrary()
	if err != nil {
		return err
	}
	b.mb = library
	b.mb.init()

	width, height := b.clientSize()
	webview := b.mb.createWebWindow(mbWindowTypeControl, uintptr(b.frontend.mainWindow.Handle()), 0, 0, width, height)
	if webview == 0 {
		return errors.New("mbCreateWebWindow returned NULL_WEBVIEW")
	}
	b.webview = webview
	miniblinkBackends.Store(int64(webview), b)

	b.mb.setContextMenuEnabled(webview, b.frontendOptions().EnableDefaultContextMenu || b.frontend.debug)
	if opts := b.frontendOptions().Windows; opts != nil {
		if opts.ZoomFactor > 0.0 {
			b.frontend.logger.Warning("Miniblink backend does not yet support Windows.ZoomFactor")
		}
		if opts.WebviewIsTransparent {
			b.mb.setTransparent(webview, true)
		}
		if opts.WebviewUserDataPath != "" {
			cookiePath := filepath.Join(opts.WebviewUserDataPath, "miniblink-cookie.dat")
			storagePath := filepath.Join(opts.WebviewUserDataPath, "miniblink-localstorage")
			b.mb.setCookieJarFullPath(webview, cookiePath)
			b.mb.setLocalStorageFullPath(webview, storagePath)
		}
	}
	if b.frontendOptions().DragAndDrop != nil && b.frontendOptions().DragAndDrop.DisableWebViewDrop {
		b.mb.setDragDropEnable(webview, false)
		b.mb.setDragEnable(webview, false)
	}

	b.mb.onJsQuery(webview, miniblinkOnJsQueryCallback, 0)
	b.mb.onDocumentReady(webview, miniblinkDocumentReadyCallback, 0)
	b.mb.onLoadURLBegin(webview, miniblinkLoadURLBeginCallback, 0)
	if b.mb.supportsDownload() {
		b.mb.onDownloadInBlinkThread(webview, miniblinkDownloadCallback, 0)
	} else {
		b.frontend.logger.Warning("Miniblink DLL does not export download dialog APIs; browser downloads are disabled")
	}
	if b.mb.supportsConsole() {
		b.mb.onConsole(webview, miniblinkConsoleCallback, 0)
	} else {
		b.frontend.logger.Warning("Miniblink DLL does not export mbOnConsole; browser console logging is disabled")
	}

	initialURL := b.frontend.startURL.String()
	if b.frontend.assets != nil && (b.frontend.startURL.Path == "" || b.frontend.startURL.Path == "/") {
		urlWithIndex := *b.frontend.startURL
		urlWithIndex.Path = "/index.html"
		initialURL = urlWithIndex.String()
	}

	b.Resize()
	b.mb.runJS(webview, b.ipcScript())
	b.mb.loadURL(webview, initialURL)
	return nil
}

func (b *miniblinkBackend) frontendOptions() *options.App {
	return b.frontend.frontendOptions
}

func (b *miniblinkBackend) Resize() {
	if b.webview == 0 || b.frontend.mainWindow == nil {
		return
	}

	width, height := b.clientSize()
	b.mb.resize(b.webview, width, height)
}

func (b *miniblinkBackend) clientSize() (int, int) {
	rect := w32.GetClientRect(b.frontend.mainWindow.Handle())
	width := int(rect.Right - rect.Left - b.padding.Left - b.padding.Right)
	height := int(rect.Bottom - rect.Top - b.padding.Top - b.padding.Bottom)
	if width < 0 {
		width = 0
	}
	if height < 0 {
		height = 0
	}
	return width, height
}

func (b *miniblinkBackend) Eval(script string) {
	if b.webview == 0 {
		return
	}
	if b.queueEvalUntilRuntimeReady(script) {
		return
	}
	b.mb.runJS(b.webview, script)
}

func (b *miniblinkBackend) Show() error {
	if b.webview == 0 {
		return nil
	}
	b.mb.showWindow(b.webview, true)
	return nil
}

func (b *miniblinkBackend) Hide() error {
	if b.webview == 0 {
		return nil
	}
	b.mb.showWindow(b.webview, false)
	return nil
}

func (b *miniblinkBackend) Focus() {
	if b.webview != 0 {
		b.mb.setFocus(b.webview)
	}
}

func (b *miniblinkBackend) Close() {
	if b.mb == nil {
		return
	}

	if b.webview != 0 {
		webview := b.webview
		b.webview = 0
		miniblinkBackends.Delete(int64(webview))
		b.mb.destroyWebView(webview)
	}
	b.mb.shutdown()
}

func (b *miniblinkBackend) NotifyParentWindowPositionChanged() {
}

func (b *miniblinkBackend) SetPadding(padding browserPadding) {
	if b.padding == padding {
		return
	}
	b.padding = padding
	b.Resize()
}

func (b *miniblinkBackend) SetBackgroundColour(col *options.RGBA) error {
	if col != nil {
		win32SetBackgroundColour(b.frontend.mainWindow.Handle(), col)
	}
	return nil
}

func (b *miniblinkBackend) handleJSQuery(message string) {
	b.frontend.logger.Debug("[Miniblink bridge] JS query: %s", message)

	var pendingEval []string
	if message == "runtime:ready" {
		pendingEval = b.markRuntimeReady()
	}

	b.frontend.processBrowserMessage(message)

	if len(pendingEval) != 0 {
		if !b.frontend.mainWindow.Invoke(func() {
			b.runEvalScripts(pendingEval)
		}) {
			b.frontend.logger.Warning("Invoke: PostMessage failed -- pending Miniblink scripts may be delayed")
		}
	}
}

func (b *miniblinkBackend) queueEvalUntilRuntimeReady(script string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.runtimeReady {
		return false
	}
	b.pendingEval = append(b.pendingEval, script)
	return true
}

func (b *miniblinkBackend) markRuntimeReady() []string {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.runtimeReady {
		return nil
	}
	b.runtimeReady = true
	pendingEval := b.pendingEval
	b.pendingEval = nil
	return pendingEval
}

func (b *miniblinkBackend) resetRuntimeReady() {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.runtimeReady = false
}

func (b *miniblinkBackend) runEvalScripts(scripts []string) {
	if b.webview == 0 {
		return
	}
	for _, script := range scripts {
		b.mb.runJS(b.webview, script)
	}
}

func (b *miniblinkBackend) ipcScript() string {
	script := miniblinkIPC
	bindingsJSON, ok := b.bindingsJSON()
	if !ok {
		return script
	}

	bindingsString, err := json.Marshal(bindingsJSON)
	if err != nil {
		b.frontend.logger.Error("Unable to marshal Miniblink bindings recovery script: %s", err)
		return script
	}

	return script + fmt.Sprintf(miniblinkBindingsIPC, string(bindingsString))
}

func (b *miniblinkBackend) bindingsJSON() (string, bool) {
	if b.frontend.bindings == nil {
		return "", false
	}
	if obfuscated, _ := b.frontend.ctx.Value("obfuscated").(bool); obfuscated {
		return "", false
	}
	bindingsJSON, err := b.frontend.bindings.ToJSON()
	if err != nil {
		b.frontend.logger.Error("Unable to generate Miniblink bindings recovery script: %s", err)
		return "", false
	}
	return bindingsJSON, bindingsJSON != ""
}

func (b *miniblinkBackend) handleConsole(level int, message string, sourceName string, sourceLine uint, stackTrace string) {
	if message == "" {
		return
	}

	location := sourceName
	if sourceLine > 0 {
		location = fmt.Sprintf("%s:%d", sourceName, sourceLine)
	}
	if location == "" {
		location = "unknown"
	}

	if stackTrace != "" {
		message = fmt.Sprintf("%s\n%s", message, stackTrace)
	}

	switch level {
	case mbLevelDebug:
		b.frontend.logger.Debug("[Miniblink console] %s: %s", location, message)
	case mbLevelWarning:
		b.frontend.logger.Warning("[Miniblink console] %s: %s", location, message)
	case mbLevelError, mbLevelRevokedError:
		b.frontend.logger.Error("[Miniblink console] %s: %s", location, message)
	case mbLevelLog, mbLevelInfo:
		b.frontend.logger.Info("[Miniblink console] %s: %s", location, message)
	default:
		b.frontend.logger.Info("[Miniblink console] %s: %s", location, message)
	}
}

func (b *miniblinkBackend) handleDocumentReady() {
	b.mu.Lock()
	firstReady := !b.ready
	b.ready = true
	b.mu.Unlock()

	b.frontend.mainWindow.Invoke(func() {
		b.mb.runJS(b.webview, b.ipcScript())
		if firstReady {
			b.frontend.navigationCompleted()
		} else if b.frontendOptions().OnDomReady != nil {
			go b.frontendOptions().OnDomReady(b.frontend.ctx)
		}
	})
}

func (b *miniblinkBackend) handleLoadURLBegin(rawURL string, job uintptr) bool {
	if b.frontend.assets == nil {
		return false
	}

	reqURL, err := url.ParseRequestURI(rawURL)
	if err != nil {
		b.frontend.logger.Error("Unable to parse Miniblink request uri %s: %s", rawURL, err)
		return false
	}
	if reqURL.Scheme != b.frontend.startURL.Scheme || reqURL.Host != b.frontend.startURL.Host {
		return false
	}

	req := newMiniblinkRequest(rawURL, b.frontend.startURL.Host, func(rw *miniblinkResponseWriter) error {
		body := rw.body.Bytes()
		contentType := miniblinkResponseMIMEType(reqURL.Path, rw.Header(), body)
		if strings.EqualFold(contentType, "text/html") && miniblinkMainPagePath(reqURL.Path) {
			b.resetRuntimeReady()
		}
		b.mb.netSetMIMEType(job, contentType)
		b.mb.netSetHTTPHeaderField(job, assetserver.HeaderContentType, contentType, true)
		b.mb.netSetData(job, body)
		return nil
	})
	if err := req.ServeAndFlush(b.frontend.assets); err != nil {
		b.frontend.logger.Error("Unable to serve Miniblink asset request %s: %s", rawURL, err)
	}
	return true
}

func (b *miniblinkBackend) handleDownloadInBlinkThread(webview uintptr, expectedContentLength uintptr, rawURL uintptr, mime uintptr, disposition uintptr, job uintptr, dataBind uintptr) int {
	if !b.mb.supportsDownload() {
		return mbDownloadOptCancel
	}
	return b.mb.popupDialogAndDownload(webview, expectedContentLength, rawURL, mime, disposition, job, dataBind)
}

func win32SetBackgroundColour(hwnd w32.HWND, col *options.RGBA) {
	win32.SetBackgroundColour(hwnd, col.R, col.G, col.B)
}

func normalizeMiniblinkMIMEType(contentType string) string {
	if mimeType, _, err := mime.ParseMediaType(contentType); err == nil {
		return mimeType
	}
	if idx := strings.IndexByte(contentType, ';'); idx >= 0 {
		contentType = contentType[:idx]
	}
	return strings.TrimSpace(contentType)
}

func miniblinkResponseMIMEType(urlPath string, header http.Header, body []byte) string {
	contentType := header.Get(webview.HeaderContentType)
	if contentType == "" {
		contentType = header.Get(assetserver.HeaderContentType)
	}
	contentType = normalizeMiniblinkMIMEType(contentType)
	if contentType == "" || contentType == "application/octet-stream" {
		contentType = normalizeMiniblinkMIMEType(assetserver.GetMimetype(miniblinkAssetFilename(urlPath), body))
	}
	if contentType == "" {
		return "application/octet-stream"
	}
	return contentType
}

func miniblinkAssetFilename(urlPath string) string {
	filename := path.Clean(strings.TrimPrefix(urlPath, "/"))
	if filename == "." {
		return "index.html"
	}
	if strings.HasSuffix(urlPath, "/") {
		return path.Join(filename, "index.html")
	}
	return filename
}

func miniblinkMainPagePath(urlPath string) bool {
	return urlPath == "" || urlPath == "/" || urlPath == "/index.html"
}

func miniblinkOnJsQuery(webView uintptr, param uintptr, es uintptr, queryID int64, customMsg int32, request uintptr) uintptr {
	backend, ok := miniblinkBackends.Load(int64(webView))
	if !ok {
		return 0
	}
	message := w.BytePtrToString((*byte)(unsafe.Pointer(request)))
	b := backend.(*miniblinkBackend)
	b.handleJSQuery(message)
	b.mb.responseQuery(webView, queryID, int(customMsg), "")
	return 0
}

func miniblinkOnDocumentReady(webView uintptr, param uintptr, frameID uintptr) uintptr {
	backend, ok := miniblinkBackends.Load(int64(webView))
	if !ok {
		return 0
	}
	backend.(*miniblinkBackend).handleDocumentReady()
	return 0
}

func miniblinkOnLoadUrlBegin(webView uintptr, param uintptr, rawURL uintptr, job uintptr) uintptr {
	backend, ok := miniblinkBackends.Load(int64(webView))
	if !ok {
		return 0
	}
	if backend.(*miniblinkBackend).handleLoadURLBegin(w.BytePtrToString((*byte)(unsafe.Pointer(rawURL))), job) {
		return 1
	}
	return 0
}

func miniblinkOnConsole(webView uintptr, param uintptr, level uintptr, message uintptr, sourceName uintptr, sourceLine uintptr, stackTrace uintptr) uintptr {
	backend, ok := miniblinkBackends.Load(int64(webView))
	if !ok {
		return 0
	}
	backend.(*miniblinkBackend).handleConsole(
		int(level),
		miniblinkString(message),
		miniblinkString(sourceName),
		uint(sourceLine),
		miniblinkString(stackTrace),
	)
	return 0
}

func miniblinkOnDownloadInBlinkThread(webView uintptr, param uintptr, expectedContentLength uintptr, rawURL uintptr, mime uintptr, disposition uintptr, job uintptr, dataBind uintptr) uintptr {
	backend, ok := miniblinkBackends.Load(int64(webView))
	if !ok {
		return mbDownloadOptCancel
	}
	return uintptr(backend.(*miniblinkBackend).handleDownloadInBlinkThread(webView, expectedContentLength, rawURL, mime, disposition, job, dataBind))
}

func miniblinkString(value uintptr) string {
	if value == 0 {
		return ""
	}
	return w.BytePtrToString((*byte)(unsafe.Pointer(value)))
}

type miniblinkRequest struct {
	url    string
	method string
	header http.Header
	body   io.ReadCloser
	rw     *miniblinkResponseWriter
	flush  func(*miniblinkResponseWriter) error
}

func newMiniblinkRequest(rawURL string, host string, flush func(*miniblinkResponseWriter) error) *miniblinkRequest {
	return &miniblinkRequest{
		url:    rawURL,
		method: http.MethodGet,
		header: http.Header{
			assetserver.HeaderHost:      []string{host},
			assetserver.HeaderUserAgent: []string{assetserver.WailsUserAgentValue},
		},
		body:  http.NoBody,
		flush: flush,
	}
}

func (r *miniblinkRequest) URL() (string, error) {
	return r.url, nil
}

func (r *miniblinkRequest) Method() (string, error) {
	return r.method, nil
}

func (r *miniblinkRequest) Header() (http.Header, error) {
	return r.header.Clone(), nil
}

func (r *miniblinkRequest) Body() (io.ReadCloser, error) {
	return r.body, nil
}

func (r *miniblinkRequest) Response() webview.ResponseWriter {
	if r.rw == nil {
		r.rw = &miniblinkResponseWriter{
			header: http.Header{},
			body:   bytes.Buffer{},
			flush:  r.flush,
		}
	}
	return r.rw
}

func (r *miniblinkRequest) Close() error {
	return r.Response().Finish()
}

type miniblinkResponseWriter struct {
	header      http.Header
	body        bytes.Buffer
	code        int
	wroteHeader bool
	finished    bool
	flush       func(*miniblinkResponseWriter) error
}

func (rw *miniblinkResponseWriter) Header() http.Header {
	return rw.header
}

func (rw *miniblinkResponseWriter) Write(buf []byte) (int, error) {
	if rw.finished {
		return 0, errors.New("Miniblink response already finished")
	}
	rw.WriteHeader(http.StatusOK)
	return rw.body.Write(buf)
}

func (rw *miniblinkResponseWriter) WriteHeader(code int) {
	if rw.wroteHeader || rw.finished {
		return
	}
	rw.code = code
	rw.wroteHeader = true
}

func (rw *miniblinkResponseWriter) Finish() error {
	if !rw.wroteHeader {
		rw.WriteHeader(http.StatusNotImplemented)
	}
	if rw.finished {
		return nil
	}
	rw.finished = true
	if rw.flush != nil {
		return rw.flush(rw)
	}
	return nil
}

func (r *miniblinkRequest) ServeAndFlush(assetServer *assetserver.AssetServer) error {
	resp := r.Response().(*miniblinkResponseWriter)
	resp.flush = r.flush
	assetServer.ServeWebViewRequestSync(r)
	return nil
}

type miniblinkLibrary struct {
	dll *w.DLL

	cstringsMu sync.Mutex
	cstrings   map[string][]byte

	shutdownOnce sync.Once

	mbInit                    *w.Proc
	mbUninit                  *w.Proc
	mbCreateWebWindow         *w.Proc
	mbDestroyWebView          *w.Proc
	mbResize                  *w.Proc
	mbLoadURL                 *w.Proc
	mbRunJs                   *w.Proc
	mbWebFrameGetMainFrame    *w.Proc
	mbOnJsQuery               *w.Proc
	mbResponseQuery           *w.Proc
	mbOnDocumentReady         *w.Proc
	mbOnLoadUrlBegin          *w.Proc
	mbOnConsole               *w.Proc
	mbOnDownloadInBlinkThread *w.Proc
	mbPopupDialogAndDownload  *w.Proc
	mbExitMessageLoop         *w.Proc
	mbNetSetData              *w.Proc
	mbNetSetMIMEType          *w.Proc
	mbNetSetHTTPHeaderField   *w.Proc
	mbShowWindow              *w.Proc
	mbSetFocus                *w.Proc
	mbSetContextMenuEnabled   *w.Proc
	mbSetTransparent          *w.Proc
	mbSetCookieJarFullPath    *w.Proc
	mbSetLocalStorageFullPath *w.Proc
	mbSetDragDropEnable       *w.Proc
	mbSetDragEnable           *w.Proc
}

var (
	miniblinkLibraryOnce sync.Once
	miniblinkLibraryInst *miniblinkLibrary
	miniblinkLibraryErr  error
)

func loadMiniblinkLibrary() (*miniblinkLibrary, error) {
	miniblinkLibraryOnce.Do(func() {
		dllPath, err := findMiniblinkDLL()
		if err != nil {
			miniblinkLibraryErr = err
			return
		}
		dll, err := w.LoadDLL(dllPath)
		if err != nil {
			miniblinkLibraryErr = fmt.Errorf("load Miniblink DLL %q: %w", dllPath, err)
			return
		}
		library := &miniblinkLibrary{dll: dll}
		required := []struct {
			name string
			proc **w.Proc
		}{
			{name: "mbInit", proc: &library.mbInit},
			{name: "mbUninit", proc: &library.mbUninit},
			{name: "mbCreateWebWindow", proc: &library.mbCreateWebWindow},
			{name: "mbDestroyWebView", proc: &library.mbDestroyWebView},
			{name: "mbResize", proc: &library.mbResize},
			{name: "mbLoadURL", proc: &library.mbLoadURL},
			{name: "mbRunJs", proc: &library.mbRunJs},
			{name: "mbWebFrameGetMainFrame", proc: &library.mbWebFrameGetMainFrame},
			{name: "mbOnJsQuery", proc: &library.mbOnJsQuery},
			{name: "mbResponseQuery", proc: &library.mbResponseQuery},
			{name: "mbOnDocumentReady", proc: &library.mbOnDocumentReady},
			{name: "mbOnLoadUrlBegin", proc: &library.mbOnLoadUrlBegin},
			{name: "mbNetSetData", proc: &library.mbNetSetData},
			{name: "mbNetSetMIMEType", proc: &library.mbNetSetMIMEType},
			{name: "mbNetSetHTTPHeaderFieldUtf8", proc: &library.mbNetSetHTTPHeaderField},
			{name: "mbShowWindow", proc: &library.mbShowWindow},
			{name: "mbSetFocus", proc: &library.mbSetFocus},
		}
		for _, item := range required {
			proc, err := dll.FindProc(item.name)
			if err != nil {
				miniblinkLibraryErr = fmt.Errorf("find Miniblink procedure %s in %q: %w", item.name, dllPath, err)
				return
			}
			*item.proc = proc
		}

		optional := []struct {
			name string
			proc **w.Proc
		}{
			{name: "mbSetContextMenuEnabled", proc: &library.mbSetContextMenuEnabled},
			{name: "mbSetTransparent", proc: &library.mbSetTransparent},
			{name: "mbSetCookieJarFullPath", proc: &library.mbSetCookieJarFullPath},
			{name: "mbSetLocalStorageFullPath", proc: &library.mbSetLocalStorageFullPath},
			{name: "mbSetDragDropEnable", proc: &library.mbSetDragDropEnable},
			{name: "mbSetDragEnable", proc: &library.mbSetDragEnable},
			{name: "mbOnConsole", proc: &library.mbOnConsole},
			{name: "mbOnDownloadInBlinkThread", proc: &library.mbOnDownloadInBlinkThread},
			{name: "mbPopupDialogAndDownload", proc: &library.mbPopupDialogAndDownload},
			{name: "mbExitMessageLoop", proc: &library.mbExitMessageLoop},
		}
		for _, item := range optional {
			if proc, err := dll.FindProc(item.name); err == nil {
				*item.proc = proc
			}
		}

		miniblinkLibraryInst = library
	})
	return miniblinkLibraryInst, miniblinkLibraryErr
}

func findMiniblinkDLL() (string, error) {
	if path := os.Getenv("WAILS_MINIBLINK_DLL"); path != "" {
		return path, nil
	}

	name := "mb108_x64.dll"
	if runtime.GOARCH == "386" {
		name = "mb108_x32.dll"
	}

	candidates := []string{"mb.dll", name}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), name))
	}
	if root, ok := findRepoRoot(); ok {
		archDir := "win_x64"
		if runtime.GOARCH == "386" {
			archDir = "win_x32"
		}
		candidates = append(candidates, filepath.Join(root, "miniblink108", "bin", archDir, name))
	}

	for _, candidate := range candidates {
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("unable to find %s; set WAILS_MINIBLINK_DLL to the DLL path", name)
}

func findRepoRoot() (string, bool) {
	dir, err := os.Getwd()
	if err != nil {
		return "", false
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "miniblink108")); err == nil {
			return dir, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

func (m *miniblinkLibrary) init() {
	m.mbInit.Call(0)
}

func (m *miniblinkLibrary) createWebWindow(windowType int, parent uintptr, x int, y int, width int, height int) uintptr {
	ret, _, _ := m.mbCreateWebWindow.Call(
		uintptr(windowType),
		parent,
		uintptr(x),
		uintptr(y),
		uintptr(width),
		uintptr(height),
	)
	return ret
}

func (m *miniblinkLibrary) destroyWebView(webview uintptr) {
	m.mbDestroyWebView.Call(webview)
}

func (m *miniblinkLibrary) shutdown() {
	m.shutdownOnce.Do(func() {
		if m.mbExitMessageLoop != nil {
			m.mbExitMessageLoop.Call()
		}
		m.mbUninit.Call()
	})
}

func (m *miniblinkLibrary) resize(webview uintptr, width int, height int) {
	m.mbResize.Call(webview, uintptr(width), uintptr(height))
}

func (m *miniblinkLibrary) loadURL(webview uintptr, rawURL string) {
	urlPtr, err := w.BytePtrFromString(rawURL)
	if err != nil {
		return
	}
	m.mbLoadURL.Call(webview, uintptr(unsafe.Pointer(urlPtr)))
}

func (m *miniblinkLibrary) runJS(webview uintptr, script string) {
	scriptPtr, err := w.BytePtrFromString(script)
	if err != nil {
		return
	}
	frame := m.mainFrame(webview)
	m.mbRunJs.Call(webview, frame, uintptr(unsafe.Pointer(scriptPtr)), 0, 0, 0, 0)
}

func (m *miniblinkLibrary) mainFrame(webview uintptr) uintptr {
	ret, _, _ := m.mbWebFrameGetMainFrame.Call(webview)
	return ret
}

func (m *miniblinkLibrary) onJsQuery(webview uintptr, callback uintptr, param uintptr) {
	m.mbOnJsQuery.Call(webview, callback, param)
}

func (m *miniblinkLibrary) responseQuery(webview uintptr, queryID int64, customMsg int, response string) {
	responsePtr, err := w.BytePtrFromString(response)
	if err != nil {
		return
	}
	m.mbResponseQuery.Call(webview, uintptr(queryID), uintptr(customMsg), uintptr(unsafe.Pointer(responsePtr)))
}

func (m *miniblinkLibrary) onDocumentReady(webview uintptr, callback uintptr, param uintptr) {
	m.mbOnDocumentReady.Call(webview, callback, param)
}

func (m *miniblinkLibrary) onLoadURLBegin(webview uintptr, callback uintptr, param uintptr) {
	m.mbOnLoadUrlBegin.Call(webview, callback, param)
}

func (m *miniblinkLibrary) supportsConsole() bool {
	return m.mbOnConsole != nil
}

func (m *miniblinkLibrary) onConsole(webview uintptr, callback uintptr, param uintptr) {
	if m.mbOnConsole == nil {
		return
	}
	m.mbOnConsole.Call(webview, callback, param)
}

func (m *miniblinkLibrary) supportsDownload() bool {
	return m.mbOnDownloadInBlinkThread != nil && m.mbPopupDialogAndDownload != nil
}

func (m *miniblinkLibrary) onDownloadInBlinkThread(webview uintptr, callback uintptr, param uintptr) {
	if m.mbOnDownloadInBlinkThread == nil {
		return
	}
	m.mbOnDownloadInBlinkThread.Call(webview, callback, param)
}

func (m *miniblinkLibrary) popupDialogAndDownload(webview uintptr, expectedContentLength uintptr, rawURL uintptr, mime uintptr, disposition uintptr, job uintptr, dataBind uintptr) int {
	ret, _, _ := m.mbPopupDialogAndDownload.Call(
		webview,
		0,
		expectedContentLength,
		rawURL,
		mime,
		disposition,
		job,
		dataBind,
		0,
	)
	return int(ret)
}

func (m *miniblinkLibrary) netSetMIMEType(job uintptr, contentType string) {
	contentTypePtr := m.persistentCString(contentType)
	m.mbNetSetMIMEType.Call(job, uintptr(unsafe.Pointer(contentTypePtr)))
}

func (m *miniblinkLibrary) netSetHTTPHeaderField(job uintptr, key string, value string, response bool) {
	keyPtr := m.persistentCString(key)
	valuePtr := m.persistentCString(value)
	m.mbNetSetHTTPHeaderField.Call(
		job,
		uintptr(unsafe.Pointer(keyPtr)),
		uintptr(unsafe.Pointer(valuePtr)),
		boolArg(response),
	)
}

func (m *miniblinkLibrary) netSetData(job uintptr, data []byte) {
	if len(data) == 0 {
		m.mbNetSetData.Call(job, 0, 0)
		return
	}
	m.mbNetSetData.Call(job, uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)))
}

func (m *miniblinkLibrary) showWindow(webview uintptr, show bool) {
	m.mbShowWindow.Call(webview, boolArg(show))
}

func (m *miniblinkLibrary) setFocus(webview uintptr) {
	m.mbSetFocus.Call(webview)
}

func (m *miniblinkLibrary) setContextMenuEnabled(webview uintptr, enabled bool) {
	if m.mbSetContextMenuEnabled == nil {
		return
	}
	m.mbSetContextMenuEnabled.Call(webview, boolArg(enabled))
}

func (m *miniblinkLibrary) setTransparent(webview uintptr, transparent bool) {
	if m.mbSetTransparent == nil {
		return
	}
	m.mbSetTransparent.Call(webview, boolArg(transparent))
}

func (m *miniblinkLibrary) setCookieJarFullPath(webview uintptr, path string) {
	if m.mbSetCookieJarFullPath == nil {
		return
	}
	pathPtr, err := w.UTF16PtrFromString(path)
	if err != nil {
		return
	}
	m.mbSetCookieJarFullPath.Call(webview, uintptr(unsafe.Pointer(pathPtr)))
}

func (m *miniblinkLibrary) setLocalStorageFullPath(webview uintptr, path string) {
	if m.mbSetLocalStorageFullPath == nil {
		return
	}
	pathPtr, err := w.UTF16PtrFromString(path)
	if err != nil {
		return
	}
	m.mbSetLocalStorageFullPath.Call(webview, uintptr(unsafe.Pointer(pathPtr)))
}

func (m *miniblinkLibrary) setDragDropEnable(webview uintptr, enabled bool) {
	if m.mbSetDragDropEnable == nil {
		return
	}
	m.mbSetDragDropEnable.Call(webview, boolArg(enabled))
}

func (m *miniblinkLibrary) setDragEnable(webview uintptr, enabled bool) {
	if m.mbSetDragEnable == nil {
		return
	}
	m.mbSetDragEnable.Call(webview, boolArg(enabled))
}

func (m *miniblinkLibrary) persistentCString(value string) *byte {
	m.cstringsMu.Lock()
	defer m.cstringsMu.Unlock()

	if m.cstrings == nil {
		m.cstrings = map[string][]byte{}
	}
	if data, ok := m.cstrings[value]; ok {
		return &data[0]
	}

	data := append([]byte(value), 0)
	m.cstrings[value] = data
	return &data[0]
}

func boolArg(value bool) uintptr {
	if value {
		return 1
	}
	return 0
}
