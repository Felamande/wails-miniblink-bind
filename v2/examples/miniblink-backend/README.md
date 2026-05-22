# Miniblink Backend Example

This example shows that a Wails v2 app can use the Miniblink Windows backend without changing the public Wails app code. The backend is selected by building with the `miniblink` tag.

## Run with Miniblink

From this directory:

```powershell
$env:WAILS_MINIBLINK_DLL = "D:\dev\miniblink_bridge_wails\wails\miniblink108\bin\win_x64\mb108_x64.dll"
go run -tags "desktop,production,miniblink" .
```

For 32-bit builds, point `WAILS_MINIBLINK_DLL` at `miniblink108\bin\win_x32\mb108_x32.dll`.

The backend also looks for the Miniblink DLL beside the executable, and then under a repo-local `miniblink108\bin\win_x64` or `miniblink108\bin\win_x32` directory.

## Build

```powershell
go build -tags "desktop,production,miniblink" .
```

The same app builds with the default WebView2 backend by omitting the tag:

```powershell
go build -tags "desktop,production" .
```

The `main.go` file intentionally uses the standard `wails.Run(&options.App{...})` shape. No Miniblink-specific API is exposed to application code.

You can also build through the Wails CLI. The CLI adds Wails' required tags automatically, so only the backend tag is needed:

```powershell
wails build -tags miniblink
```
