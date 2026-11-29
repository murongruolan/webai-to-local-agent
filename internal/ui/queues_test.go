package ui

import (
	"testing"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/test"

	"webAi-bridge/internal/core"
)

func TestQueuesViewRenderWithEmojiAndLogs(t *testing.T) {
	a := test.NewApp()
	defer a.Quit()
	w := test.NewWindow(nil)
	defer w.Close()
	w.Resize(fyne.NewSize(1020, 720))

	dir := t.TempDir()
	logger := core.NewLogger(dir)
	for i := 0; i < 30; i++ {
		logger.Logf("sample log line %d 😎", i)
	}
	store := core.NewStore(dir, logger)
	defer store.Close()
	hub := core.NewHub(store, logger)

	// Reproduces go-text/typesetting@v0.3.5 shaping.cutRun panic with emoji/ZWJ/variation selectors.
	store.EnqueueInbound(
		"哈哈哈哈，明白了，兄弟！测试包含复杂表情 😂😎🤣❤️‍🔥⚙️✅ 以及超长文本用于验证 Fyne 换行与截断不会崩溃，继续测试多行\n第二行 🚀🔥",
		1, nil, "https://chatgpt.com/c/test", "emoji-test-1", nil,
	)
	store.EnqueueOutbound("", "desktop-workbench", "发送测试 😎 包含表情与较长文本用于验证出栈队列卡片渲染稳定不闪退！", nil)

	d := &DesktopUI{
		app:    a,
		win:    w,
		store:  store,
		hub:    hub,
		logger: logger,
	}
	qObj := newQueuesView(d)
	w.SetContent(qObj)
	_, inPend, _, outPend, _ := store.Counts()
	for _, m := range store.ListInbound() {
		d.queues.expanded[core.DirInbound+":"+m.ID] = true
	}
	d.queues.refresh(inPend, outPend)
	w.Canvas().Capture()
	d.queues.selectSubTab("out")
	w.Canvas().Capture()
	d.queues.selectSubTab("log")
	w.Canvas().Capture()
}
