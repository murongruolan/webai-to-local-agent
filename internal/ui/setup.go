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
	"fyne.io/fyne/v2/widget"

	"webAi-bridge/internal/platform"
)

type setupView struct {
	ui *DesktopUI

	// DoubaoWork tab
	cdpStatusTxt  *canvas.Text
	exeEntry      *widget.Entry
	exeStatusTxt  *canvas.Text
	udEntry       *widget.Entry
	udStatusTxt   *canvas.Text
	portEntry     *widget.Entry
	dataRootEntry *widget.Entry

	// Trae CN tab
	traeCDPStatusTxt  *canvas.Text
	traeExeEntry      *widget.Entry
	traeExeStatusTxt  *canvas.Text
	traePortEntry     *widget.Entry
	traeSwitchRadio   *widget.RadioGroup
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
		go func() {
			paths, err := platform.PickOpenFiles("选择 DoubaoWork.exe", []string{"可执行文件 (*.exe)", "*.exe", "所有文件 (*.*)", "*.*"}, false)
			if err != nil || len(paths) == 0 {
				return
			}
			fyne.Do(func() {
				v.exeEntry.SetText(paths[0])
				v.saveConfigQuiet()
			})
		}()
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

	// ---------- Trae CN Tab ----------
	detTraeExe := platform.DetectTraePaths()
	if st.TraeExePath != "" {
		detTraeExe = st.TraeExePath
	}
	traePort := st.TraeCDPPort
	if traePort <= 0 {
		traePort = 9224
	}
	v.traeCDPStatusTxt = coloredText("CDP 检测中", colText2, 12, true)
	v.traeExeStatusTxt = coloredText("-", colText2, 11.5, false)

	v.traeExeEntry = widget.NewEntry()
	v.traeExeEntry.SetText(detTraeExe)
	v.traeExeEntry.OnChanged = func(string) { v.refreshStatuses() }

	v.traePortEntry = widget.NewEntry()
	v.traePortEntry.SetText(strconv.Itoa(traePort))

	detectTraeBtn := widget.NewButton("自动探测", func() {
		v.traeExeEntry.SetText(platform.DetectTraePaths())
		v.saveTraeConfigQuiet()
		v.refreshStatuses()
	})

	browseTraeBtn := widget.NewButton("浏览", func() {
		go func() {
			paths, err := platform.PickOpenFiles("选择 Trae CN.exe", []string{"可执行文件 (*.exe)", "*.exe", "所有文件 (*.*)", "*.*"}, false)
			if err != nil || len(paths) == 0 {
				return
			}
			fyne.Do(func() {
				v.traeExeEntry.SetText(paths[0])
				v.saveTraeConfigQuiet()
			})
		}()
	})

	saveTraeBtn := widget.NewButton("保存配置", func() {
		v.saveTraeConfigQuiet()
		dialog.ShowInformation("已保存", "Trae CN 路径与端口配置已持久化到 state.json。", ui.win)
	})

	launchTraeBtn := widget.NewButton("启动 Trae CN (CDP)", func() {
		v.saveTraeConfigQuiet()
		p := v.parsedTraePort()
		if err := platform.LaunchTraeCDP(v.traeExeEntry.Text, p); err != nil {
			dialog.ShowError(err, ui.win)
			v.refreshStatuses()
			return
		}
		ui.logger.Logf("launched Trae CN with CDP port %d", p)
		v.refreshStatuses()
		dialog.ShowInformation("已启动", fmt.Sprintf("Trae CN 已带调试端口 %d 启动（请先关闭未带调试端口的旧实例）。", p), ui.win)
	})
	launchTraeBtn.Importance = widget.HighImportance

	shortcutTraeBtn := widget.NewButton("生成桌面快捷方式", func() {
		v.saveTraeConfigQuiet()
		lnk, err := platform.CreateTraeShortcut(v.traeExeEntry.Text, v.parsedTraePort())
		if err != nil {
			dialog.ShowError(err, ui.win)
			return
		}
		dialog.ShowInformation("已生成", "桌面快捷方式已创建：\n"+lnk, ui.win)
	})

	const (
		traeModeHold       = "待发送（默认，不抢窗口）"
		traeModeAutoSwitch = "自动瞬切发送并切回原会话"
	)
	v.traeSwitchRadio = widget.NewRadioGroup([]string{traeModeHold, traeModeAutoSwitch}, func(sel string) {
		enabled := sel == traeModeAutoSwitch
		if ui.store.State().TraeAutoSwitch == enabled {
			return
		}
		ui.store.SetTraeAutoSwitch(enabled)
		if enabled {
			ui.logger.Logf("Trae CN 锁定会话策略已切换 -> 自动瞬切发送并切回原会话")
		} else {
			ui.logger.Logf("Trae CN 锁定会话策略已切换 -> 待发送（切回锁定会话后自动发送）")
		}
		ui.hub.BroadcastState()
		if enabled {
			ui.hub.TriggerInbound()
		}
	})
	v.traeSwitchRadio.Horizontal = true
	if st.TraeAutoSwitch {
		v.traeSwitchRadio.SetSelected(traeModeAutoSwitch)
	} else {
		v.traeSwitchRadio.SetSelected(traeModeHold)
	}

	traeNote := widget.NewLabel("说明：Trae CN 无需创建 Junction 目录联接，直接以 --remote-debugging-port 启动即可连接 SOLO 模式（若已打开旧版普通窗口，需先完全退出后再用此按钮启动）。锁定会话后，后台仍会自动抓取锁定会话的文字/附件/问题选择器上行；切走期间的下行消息按上方策略处理（瞬切模式会自动避开你在其他会话输入的未发草稿）。")
	traeNote.Wrapping = fyne.TextWrapWord

	traeTabBody := makeCard(colCardBg, colBorder, container.NewVBox(
		container.NewBorder(nil, nil, v.traeCDPStatusTxt, detectTraeBtn),
		container.NewBorder(nil, nil, widget.NewLabel("Trae CN.exe"), v.traeExeStatusTxt),
		container.NewBorder(nil, nil, nil, browseTraeBtn, v.traeExeEntry),
		container.NewGridWithColumns(2,
			container.NewVBox(widget.NewLabel("CDP 端口（默认 9224，与豆包 9223 互不冲突）"), v.traePortEntry),
			container.NewVBox(widget.NewLabel("支持模式"), widget.NewLabel("SOLO 独立窗口（solo-lite）")),
		),
		container.NewVBox(
			widget.NewLabel("锁定会话未在前台时（下行发送策略）"),
			v.traeSwitchRadio,
		),
		traeNote,
		container.NewHBox(launchTraeBtn, shortcutTraeBtn, saveTraeBtn),
	))

	moreTabBody := makeCard(colCardBg, colBorder, container.NewVBox(
		coloredText("后续接入预留", colText2, 13, true),
		widget.NewLabel("Trae CN IDE 完整编辑器模式 · 后续扩展"),
		widget.NewLabel("WorkBuddy (Electron CDP) · 待接入"),
		widget.NewLabel("Codex CLI · 待接入"),
	))

	tabs := container.NewAppTabs(
		container.NewTabItem("豆包工作版", container.NewVScroll(doubaoTabBody)),
		container.NewTabItem("Trae CN", container.NewVScroll(traeTabBody)),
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

func (v *setupView) parsedTraePort() int {
	p, err := strconv.Atoi(strings.TrimSpace(v.traePortEntry.Text))
	if err != nil || p <= 0 || p > 65535 {
		return 9224
	}
	return p
}

func (v *setupView) saveConfigQuiet() {
	v.ui.store.SetDoubaoEnv(v.exeEntry.Text, v.udEntry.Text, v.autoBridgeDir(), v.parsedPort())
}

func (v *setupView) saveTraeConfigQuiet() {
	v.ui.store.SetTraeEnv(v.traeExeEntry.Text, v.parsedTraePort())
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

	traeExe := strings.TrimSpace(v.traeExeEntry.Text)
	if fi, err := os.Stat(traeExe); err == nil && !fi.IsDir() {
		v.traeExeStatusTxt.Text = "✓ 存在"
		v.traeExeStatusTxt.Color = colGreen
	} else {
		v.traeExeStatusTxt.Text = "✗ 未找到"
		v.traeExeStatusTxt.Color = colRed
	}
	v.traeExeStatusTxt.Refresh()

	tp := v.parsedTraePort()
	if platform.IsPortListening(fmt.Sprintf("127.0.0.1:%d", tp)) {
		v.traeCDPStatusTxt.Text = fmt.Sprintf("● CDP :%d 在线", tp)
		v.traeCDPStatusTxt.Color = colGreen
	} else {
		v.traeCDPStatusTxt.Text = fmt.Sprintf("○ CDP :%d 未启动", tp)
		v.traeCDPStatusTxt.Color = colAmber
	}
	v.traeCDPStatusTxt.Refresh()
}
