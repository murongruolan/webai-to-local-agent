// WebAI ↔ 本地Agent 桥接中枢 v3 (Go Authority Hub + WebSocket + Fyne Desktop UI)
package main

import (
	"context"
	_ "embed"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/widget"

	"webAi-bridge/internal/adapters/doubao_work"
	"webAi-bridge/internal/adapters/trae_cn"
	"webAi-bridge/internal/core"
	"webAi-bridge/internal/platform"
	"webAi-bridge/internal/ui"
)

//go:embed assets/icon.ico
var iconFile []byte

//go:embed VERSION
var versionFile string

func main() {
	root := platform.ResolveDataRoot(core.DefaultDataRoot)
	logger := core.NewLogger(filepath.Join(root, "logs"))
	store := core.NewStore(root, logger)
	hub := core.NewHub(store, logger)

	cdpBase := os.Getenv("DOUBAO_CDP_URL")
	if cdpBase == "" {
		if port := store.State().DoubaoCDPPort; port > 0 {
			cdpBase = fmt.Sprintf("http://127.0.0.1:%d", port)
		}
	}
	hub.RegisterAdapter(doubao_work.NewAdapter(hub, store.Root(), logger, cdpBase))

	traeCDPBase := os.Getenv("TRAE_CDP_URL")
	if traeCDPBase == "" {
		if port := store.State().TraeCDPPort; port > 0 {
			traeCDPBase = fmt.Sprintf("http://127.0.0.1:%d", port)
		}
	}
	hub.RegisterAdapter(trae_cn.NewAdapter(hub, store.Root(), logger, traeCDPBase))
	hub.Start()

	ln, err := net.Listen("tcp", core.ListenAddr)
	if err != nil {
		logger.Logf("FATAL: cannot listen %s: %v", core.ListenAddr, err)
		showPortConflictWindow(err)
		hub.Stop()
		store.Close()
		return
	}

	srv := &http.Server{
		Handler:           core.SetupRoutes(hub, store, logger),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		logger.Logf("v3 hub listening on http://%s (ws://%s/ws/extension) root=%s", core.ListenAddr, core.ListenAddr, root)
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			logger.Logf("http server error: %v", err)
		}
	}()

	desktop := ui.NewDesktopUI(hub, store, logger, iconFile, strings.TrimSpace(versionFile))
	desktop.Run()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	hub.Stop()
	store.Close()
}

func showPortConflictWindow(listenErr error) {
	a := app.New()
	a.Settings().SetTheme(ui.NewBridgeTheme())
	w := a.NewWindow("AI 桥接中枢 - 端口冲突")
	w.Resize(fyne.NewSize(420, 160))
	msg := widget.NewLabel(fmt.Sprintf("端口 %s 已被占用，无法启动：\n%v", core.ListenAddr, listenErr))
	msg.Wrapping = fyne.TextWrapWord
	btn := widget.NewButton("退出", func() { a.Quit() })
	btn.Importance = widget.HighImportance
	w.SetContent(container.NewPadded(container.NewVBox(msg, btn)))
	w.ShowAndRun()
}
