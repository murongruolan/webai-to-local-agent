package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/storage"
	"fyne.io/fyne/v2/widget"

	"webAi-bridge/internal/platform"
)

type setupView struct {
	ui *DesktopUI

	cdpStatusTxt  *canvas.Text
	exeEntry      *widget.Entry
	exeStatusTxt  *canvas.Text
	udEntry       *widget.Entry
	udStatusTxt   *canvas.Text
	portEntry     *widget.Entry
	dataRootEntry *widget.Entry
}

func newSetupView(ui *DesktopUI) fyne.CanvasObject {
	v := &setupView{ui: ui}
	ui.setup = v

	st := ui.store.State()
	detExe, detUD, _ := platform.DetectDoubaoPaths()
	if st.DoubaoExePath != "" {
		detExe = st.DoubaoExePath
	}
	if st.DoubaoUserDataPath != "" {
		detUD = st.DoubaoUserDataPath
	}
	port := st.DoubaoCDPPort
	if port <= 0 {
		port = 9223
	}

	v.cdpStatusTxt = coloredText("CDP 检测中", colText2, 12, true)
	v.exeStatusTxt = coloredText("-", colText2, 11.5, false)
	v.udStatusTxt = coloredText("-", colText2, 11.5, false)

	v.exeEntry = widget.NewEntry()
	v.exeEntry.SetText(detExe)
	v.exeEntry.OnChanged = func(string) { v.refreshStatuses() }

	v.udEntry = widget.NewEntry()
	v.udEntry.SetText(detUD)
	v.udEntry.OnChanged = func(string) { v.refreshStatuses() }

	v.portEntry = widget.NewEntry()
	v.portEntry.SetText(strconv.Itoa(port))

	v.dataRootEntry = widget.NewEntry()
	v.dataRootEntry.SetText(ui.store.Root())
	v.dataRootEntry.Disable()

	detectBtn := widget.NewButton("自动探测", func() {
		e, u, _ := platform.DetectDoubaoPaths()
		v.exeEntry.SetText(e)
		v.udEntry.SetText(u)
		v.saveConfigQuiet()
		v.refreshStatuses()
	})

	browseExeBtn := widget.NewButton("浏览", func() {
		fd := dialog.NewFileOpen(func(rc fyne.URIReadCloser, err error) {
			if err != nil || rc == nil {
				return
			}
			_ = rc.Close()
			v.exeEntry.SetText(rc.URI().Path())
			v.saveConfigQuiet()
		}, ui.win)
		fd.Resize(fyne.NewSize(760, 500))
		fd.SetFilter(storage.NewExtensionFileFilter([]string{".exe"}))
		fd.Show()
	})

	browseUDBtn := widget.NewButton("浏览", func() {
		fd := dialog.NewFolderOpen(func(uri fyne.ListableURI, err error) {
			if err != nil || uri == nil {
				return
			}
			v.udEntry.SetText(uri.Path())
			v.saveConfigQuiet()
		}, ui.win)
		fd.Resize(fyne.NewSize(760, 500))
		fd.Show()
	})

	openDataBtn := widget.NewButton("打开目录", func() {
		platform.OpenFolderInExplorer(ui.store.Root())
	})

	saveBtn := widget.NewButton("保存配置", func() {
		v.saveConfigQuiet()
		dialog.ShowInformation("已保存", "环境路径配置已持久化到 state.json。", ui.win)
	})

	launchBtn := widget.NewButton("启动豆包 (CDP)", func() {
		v.saveConfigQuiet()
		p := v.parsedPort()
		bridgeDir := v.autoBridgeDir()
		if err := platform.CreateOrVerifyJunction(bridgeDir, v.udEntry.Text); err != nil {
			dialog.ShowError(err, ui.win)
			v.refreshStatuses()
			return
		}
		if err := platform.LaunchDoubaoCDP(v.exeEntry.Text, bridgeDir, p); err != nil {
			dialog.ShowError(err, ui.win)
			v.refreshStatuses()
			return
		}
		ui.logger.Logf("launched DoubaoWork with CDP port %d", p)
		v.refreshStatuses()
		dialog.ShowInformation("已启动", fmt.Sprintf("豆包工作版已带调试端口 %d 启动。", p), ui.win)
	})
	launchBtn.Importance = widget.HighImportance

	shortcutBtn := widget.NewButton("生成桌面快捷方式", func() {
		v.saveConfigQuiet()
		bridgeDir := v.autoBridgeDir()
		if err := platform.CreateOrVerifyJunction(bridgeDir, v.udEntry.Text); err != nil {
			dialog.ShowError(err, ui.win)
			return
		}
		lnk, err := platform.CreateDoubaoShortcut(v.exeEntry.Text, bridgeDir, v.parsedPort())
		if err != nil {
			dialog.ShowError(err, ui.win)
			return
		}
		dialog.ShowInformation("已生成", "桌面快捷方式已创建：\n"+lnk, ui.win)
	})

	doubaoTabBody := makeCard(colCardBg, colBorder, container.NewVBox(
		container.NewBorder(nil, nil, v.cdpStatusTxt, detectBtn),
		container.NewBorder(nil, nil, widget.NewLabel("DoubaoWork.exe"), v.exeStatusTxt),
		container.NewBorder(nil, nil, nil, browseExeBtn, v.exeEntry),

		container.NewBorder(nil, nil, widget.NewLabel("User Data"), v.udStatusTxt),
		container.NewBorder(nil, nil, nil, browseUDBtn, v.udEntry),

		container.NewGridWithColumns(2,
			container.NewVBox(widget.NewLabel("CDP 端口"), v.portEntry),
			container.NewVBox(widget.NewLabel("桥接数据目录"), container.NewBorder(nil, nil, nil, openDataBtn, v.dataRootEntry)),
		),

		container.NewHBox(launchBtn, shortcutBtn, saveBtn),
	))

	moreTabBody := makeCard(colCardBg, colBorder, container.NewVBox(
		coloredText("后续接入预留", colText2, 13, true),
		widget.NewLabel("WorkBuddy (Electron CDP) · 待接入"),
		widget.NewLabel("Codex CLI · 待接入"),
	))

	tabs := container.NewAppTabs(
		container.NewTabItem("豆包工作版", container.NewVScroll(doubaoTabBody)),
		container.NewTabItem("更多接入", container.NewVScroll(moreTabBody)),
	)

	v.refreshStatuses()
	return tabs
}

func (v *setupView) autoBridgeDir() string {
	ud := strings.TrimSpace(v.udEntry.Text)
	if ud != "" {
		return filepath.Join(filepath.Dir(ud), "BridgeUserData")
	}
	_, _, fallback := platform.DetectDoubaoPaths()
	return fallback
}

func (v *setupView) parsedPort() int {
	p, err := strconv.Atoi(strings.TrimSpace(v.portEntry.Text))
	if err != nil || p <= 0 || p > 65535 {
		return 9223
	}
	return p
}

func (v *setupView) saveConfigQuiet() {
	v.ui.store.SetDoubaoEnv(v.exeEntry.Text, v.udEntry.Text, v.autoBridgeDir(), v.parsedPort())
}

func (v *setupView) refreshStatuses() {
	exe := strings.TrimSpace(v.exeEntry.Text)
	if fi, err := os.Stat(exe); err == nil && !fi.IsDir() {
		v.exeStatusTxt.Text = "✓ 存在"
		v.exeStatusTxt.Color = colGreen
	} else {
		v.exeStatusTxt.Text = "✗ 未找到"
		v.exeStatusTxt.Color = colRed
	}
	v.exeStatusTxt.Refresh()

	ud := strings.TrimSpace(v.udEntry.Text)
	if fi, err := os.Stat(ud); err == nil && fi.IsDir() {
		v.udStatusTxt.Text = "✓ 存在"
		v.udStatusTxt.Color = colGreen
	} else {
		v.udStatusTxt.Text = "✗ 未找到"
		v.udStatusTxt.Color = colRed
	}
	v.udStatusTxt.Refresh()

	p := v.parsedPort()
	if platform.IsPortListening(fmt.Sprintf("127.0.0.1:%d", p)) {
		v.cdpStatusTxt.Text = fmt.Sprintf("● CDP :%d 在线", p)
		v.cdpStatusTxt.Color = colGreen
	} else {
		v.cdpStatusTxt.Text = fmt.Sprintf("○ CDP :%d 未启动", p)
		v.cdpStatusTxt.Color = colAmber
	}
	v.cdpStatusTxt.Refresh()
}
