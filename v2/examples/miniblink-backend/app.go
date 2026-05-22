package main

import (
	"context"
	"fmt"
	"time"
)

type App struct {
	ctx context.Context
}

func NewApp() *App {
	return &App{}
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
}

func (a *App) BackendStatus(name string) string {
	if name == "" {
		name = "Wails"
	}
	return fmt.Sprintf("%s is running through the selected Windows webview backend at %s.", name, time.Now().Format(time.RFC3339))
}
