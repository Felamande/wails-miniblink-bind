//go:build windows && !miniblink
// +build windows,!miniblink

package windows

import (
	"fmt"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"github.com/wailsapp/go-webview2/pkg/edge"
	"github.com/wailsapp/wails/v2/internal/frontend/desktop/windows/winc"
	"github.com/wailsapp/wails/v2/internal/frontend/desktop/windows/winc/w32"
	"github.com/wailsapp/wails/v2/pkg/assetserver"
	"github.com/wailsapp/wails/v2/pkg/assetserver/webview"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/windows"
)

type webview2Backend struct {
	frontend *Frontend
	chromium *edge.Chromium
}

func newBrowserBackend(f *Frontend) browserBackend {
	return &webview2Backend{
		frontend: f,
		chromium: edge.NewChromium(),
	}
}

func (b *webview2Backend) Setup() error {
	f := b.frontend
	chromium := b.chromium

	disableFeatues := []string{}
	if !f.frontendOptions.EnableFraudulentWebsiteDetection {
		disableFeatues = append(disableFeatues, "msSmartScreenProtection")
	}

	if opts := f.frontendOptions.Windows; opts != nil {
		chromium.DataPath = opts.WebviewUserDataPath
		chromium.BrowserPath = opts.WebviewBrowserPath

		if opts.WebviewGpuIsDisabled {
			chromium.AdditionalBrowserArgs = append(chromium.AdditionalBrowserArgs, "--disable-gpu")
		}
		if opts.WebviewDisableRendererCodeIntegrity {
			disableFeatues = append(disableFeatues, "RendererCodeIntegrity")
		}
	}

	if len(disableFeatues) > 0 {
		arg := fmt.Sprintf("--disable-features=%s", strings.Join(disableFeatues, ","))
		chromium.AdditionalBrowserArgs = append(chromium.AdditionalBrowserArgs, arg)
	}

	if f.frontendOptions.DragAndDrop != nil && f.frontendOptions.DragAndDrop.DisableWebViewDrop {
		if err := chromium.AllowExternalDrag(false); err != nil {
			f.logger.Warning("WebView failed to set AllowExternalDrag to false!")
		}
	}

	chromium.MessageCallback = b.processMessage
	chromium.MessageWithAdditionalObjectsCallback = b.processMessageWithAdditionalObjects
	chromium.WebResourceRequestedCallback = b.processRequest
	chromium.NavigationCompletedCallback = b.navigationCompleted
	chromium.AcceleratorKeyCallback = func(vkey uint) bool {
		if vkey == w32.VK_F12 && f.devtoolsEnabled {
			var keyState [256]byte
			if w32.GetKeyboardState(keyState[:]) {
				// Check if CTRL is pressed
				if keyState[w32.VK_CONTROL]&0x80 != 0 && keyState[w32.VK_SHIFT]&0x80 != 0 {
					chromium.OpenDevToolsWindow()
					return true
				}
			} else {
				f.logger.Error("Call to GetKeyboardState failed")
			}
		}
		w32.PostMessage(f.mainWindow.Handle(), w32.WM_KEYDOWN, uintptr(vkey), 0)
		return false
	}
	chromium.ProcessFailedCallback = func(sender *edge.ICoreWebView2, args *edge.ICoreWebView2ProcessFailedEventArgs) {
		kind, err := args.GetProcessFailedKind()
		if err != nil {
			f.logger.Error("GetProcessFailedKind: %s", err)
			return
		}

		f.logger.Error("WebVie2wProcess failed with kind %d", kind)
		switch kind {
		case edge.COREWEBVIEW2_PROCESS_FAILED_KIND_BROWSER_PROCESS_EXITED:
			// => The app has to recreate a new WebView to recover from this failure.
			messages := windows.DefaultMessages()
			if f.frontendOptions.Windows != nil && f.frontendOptions.Windows.Messages != nil {
				messages = f.frontendOptions.Windows.Messages
			}
			winc.Errorf(f.mainWindow, "%s", messages.WebView2ProcessCrash)
			os.Exit(-1)
		case edge.COREWEBVIEW2_PROCESS_FAILED_KIND_RENDER_PROCESS_EXITED,
			edge.COREWEBVIEW2_PROCESS_FAILED_KIND_FRAME_RENDER_PROCESS_EXITED:
			// => A new render process is created automatically and navigated to an error page.
			// => Make sure that the error page is shown.
			if !f.hasStarted {
				// NavigationCompleted didn't come in, make sure the chromium is shown
				_ = chromium.Show()
			}
			if !f.mainWindow.hasBeenShown {
				// The window has never been shown, make sure to show it
				f.ShowWindow()
			}
		}
	}

	chromium.Embed(f.mainWindow.Handle())

	if chromium.HasCapability(edge.SwipeNavigation) {
		swipeGesturesEnabled := f.frontendOptions.Windows != nil && f.frontendOptions.Windows.EnableSwipeGestures
		err := chromium.PutIsSwipeNavigationEnabled(swipeGesturesEnabled)
		if err != nil {
			return err
		}
	}
	chromium.Resize()
	settings, err := chromium.GetSettings()
	if err != nil {
		return err
	}
	err = settings.PutAreDefaultContextMenusEnabled(f.debug || f.frontendOptions.EnableDefaultContextMenu)
	if err != nil {
		return err
	}
	err = settings.PutAreDevToolsEnabled(f.devtoolsEnabled)
	if err != nil {
		return err
	}

	if opts := f.frontendOptions.Windows; opts != nil {
		if opts.ZoomFactor > 0.0 {
			chromium.PutZoomFactor(opts.ZoomFactor)
		}
		err = settings.PutIsZoomControlEnabled(opts.IsZoomControlEnabled)
		if err != nil {
			return err
		}
		err = settings.PutIsPinchZoomEnabled(!opts.DisablePinchZoom)
		if err != nil {
			return err
		}
	}

	err = settings.PutIsStatusBarEnabled(false)
	if err != nil {
		return err
	}
	err = settings.PutAreBrowserAcceleratorKeysEnabled(false)
	if err != nil {
		return err
	}

	if f.debug && f.frontendOptions.Debug.OpenInspectorOnStartup {
		chromium.OpenDevToolsWindow()
	}

	f.WindowSetBackgroundColour(f.frontendOptions.BackgroundColour)

	chromium.SetGlobalPermission(edge.CoreWebView2PermissionStateAllow)
	chromium.AddWebResourceRequestedFilter("*", edge.COREWEBVIEW2_WEB_RESOURCE_CONTEXT_ALL)
	chromium.Navigate(f.startURL.String())
	return nil
}

func (b *webview2Backend) Resize() {
	b.chromium.Resize()
}

func (b *webview2Backend) Eval(script string) {
	b.chromium.Eval(script)
}

func (b *webview2Backend) Show() error {
	return b.chromium.Show()
}

func (b *webview2Backend) Hide() error {
	return b.chromium.Hide()
}

func (b *webview2Backend) Focus() {
	b.chromium.Focus()
}

func (b *webview2Backend) Close() {
	b.chromium.ShuttingDown()
}

func (b *webview2Backend) NotifyParentWindowPositionChanged() {
	if err := b.chromium.NotifyParentWindowPositionChanged(); err != nil {
		b.frontend.logger.Error("%s", err.Error())
	}
}

func (b *webview2Backend) SetPadding(padding browserPadding) {
	b.chromium.SetPadding(edge.Rect{
		Left:   padding.Left,
		Top:    padding.Top,
		Right:  padding.Right,
		Bottom: padding.Bottom,
	})
}

func (b *webview2Backend) SetBackgroundColour(col *options.RGBA) error {
	f := b.frontend
	controller := b.chromium.GetController()
	controller2 := controller.GetICoreWebView2Controller2()

	backgroundCol := edge.COREWEBVIEW2_COLOR{
		A: col.A,
		R: col.R,
		G: col.G,
		B: col.B,
	}

	// WebView2 only has 0 and 255 as valid values.
	if backgroundCol.A > 0 && backgroundCol.A < 255 {
		backgroundCol.A = 255
	}

	if f.frontendOptions.Windows != nil && f.frontendOptions.Windows.WebviewIsTransparent {
		backgroundCol.A = 0
	}

	return controller2.PutDefaultBackgroundColor(backgroundCol)
}

func (b *webview2Backend) processRequest(req *edge.ICoreWebView2WebResourceRequest, args *edge.ICoreWebView2WebResourceRequestedEventArgs) {
	f := b.frontend
	// Setting the UserAgent on the CoreWebView2Settings clears the whole default UserAgent of the Edge browser, but
	// we want to just append our ApplicationIdentifier. So we adjust the UserAgent for every request.
	if reqHeaders, err := req.GetHeaders(); err == nil {
		useragent, _ := reqHeaders.GetHeader(assetserver.HeaderUserAgent)
		useragent = strings.Join([]string{useragent, assetserver.WailsUserAgentValue}, " ")
		reqHeaders.SetHeader(assetserver.HeaderUserAgent, useragent)
		reqHeaders.Release()
	}

	if f.assets == nil {
		// We are using the devServer let the WebView2 handle the request with its default handler
		return
	}

	//Get the request
	uri, _ := req.GetUri()
	reqUri, err := url.ParseRequestURI(uri)
	if err != nil {
		f.logger.Error("Unable to parse equest uri %s: %s", uri, err)
		return
	}

	if reqUri.Scheme != f.startURL.Scheme {
		// Let the WebView2 handle the request with its default handler
		return
	} else if reqUri.Host != f.startURL.Host {
		// Let the WebView2 handle the request with its default handler
		return
	}

	webviewRequest, err := webview.NewRequest(
		b.chromium.Environment(),
		args,
		func(fn func()) {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			if f.mainWindow.InvokeRequired() {
				var wg sync.WaitGroup
				wg.Add(1)
				f.mainWindow.Invoke(func() {
					fn()
					wg.Done()
				})
				wg.Wait()
			} else {
				fn()
			}
		})

	if err != nil {
		f.logger.Error("%s: NewRequest failed: %s", uri, err)
		return
	}

	f.assets.ServeWebViewRequest(webviewRequest)
}

func (b *webview2Backend) processMessage(message string, sender *edge.ICoreWebView2, args *edge.ICoreWebView2WebMessageReceivedEventArgs) {
	f := b.frontend
	topSource, err := sender.GetSource()
	if err != nil {
		f.logger.Error("Unable to get source from sender: %s", err.Error())
		return
	}

	senderSource, err := args.GetSource()
	if err != nil {
		f.logger.Error("Unable to get source from args: %s", err.Error())
		return
	}

	// verify both topSource and sender are allowed origins
	if !f.validBindingOrigin(topSource) || !f.validBindingOrigin(senderSource) {
		return
	}

	f.processBrowserMessage(message)
}

func (b *webview2Backend) processMessageWithAdditionalObjects(message string, sender *edge.ICoreWebView2, args *edge.ICoreWebView2WebMessageReceivedEventArgs) {
	f := b.frontend
	topSource, err := sender.GetSource()
	if err != nil {
		f.logger.Error("Unable to get source from sender: %s", err.Error())
		return
	}

	senderSource, err := args.GetSource()
	if err != nil {
		f.logger.Error("Unable to get source from args: %s", err.Error())
		return
	}

	// verify both topSource and sender are allowed origins
	if !f.validBindingOrigin(topSource) || !f.validBindingOrigin(senderSource) {
		return
	}

	if strings.HasPrefix(message, "file:drop") {
		if !f.frontendOptions.DragAndDrop.EnableFileDrop {
			return
		}
		objs, err := args.GetAdditionalObjects()
		if err != nil {
			f.logger.Error("%s", err.Error())
			return
		}

		defer objs.Release()

		count, err := objs.GetCount()
		if err != nil {
			f.logger.Error("%s", err.Error())
			return
		}

		files := make([]string, count)
		for i := uint32(0); i < count; i++ {
			_file, err := objs.GetValueAtIndex(i)
			if err != nil {
				f.logger.Error("cannot get value at %d : %s", i, err.Error())
				return
			}

			if _file == nil {
				f.logger.Warning("object at %d is not a file", i)
				continue
			}

			file := (*edge.ICoreWebView2File)(unsafe.Pointer(_file))
			defer file.Release()

			filepath, err := file.GetPath()
			if err != nil {
				f.logger.Error("cannot get path for object at %d : %s", i, err.Error())
				return
			}

			files[i] = filepath
		}

		var (
			x = "0"
			y = "0"
		)
		coords := strings.SplitN(message[10:], ":", 2)
		if len(coords) == 2 {
			x = coords[0]
			y = coords[1]
		}

		go f.dispatchMessage(fmt.Sprintf("DD:%s:%s:%s", x, y, strings.Join(files, "\n")))
		return
	}
}

func (b *webview2Backend) navigationCompleted(sender *edge.ICoreWebView2, args *edge.ICoreWebView2NavigationCompletedEventArgs) {
	b.frontend.navigationCompleted()
}
