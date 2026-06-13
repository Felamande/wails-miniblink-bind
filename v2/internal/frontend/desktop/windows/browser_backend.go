//go:build windows
// +build windows

package windows

import "github.com/wailsapp/wails/v2/pkg/options"

type browserPadding struct {
	Left   int32
	Top    int32
	Right  int32
	Bottom int32
}

type browserBackend interface {
	Setup() error
	Resize()
	Eval(script string)
	Show() error
	Hide() error
	Focus()
	Close()
	NotifyParentWindowPositionChanged()
	SetPadding(padding browserPadding)
	SetBackgroundColour(col *options.RGBA) error
}
