package platform

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func ResolveDataRoot(fallback string) string {
	if env := strings.TrimSpace(os.Getenv("BRIDGE_DATA_ROOT")); env != "" {
		return env
	}
	exe, err := os.Executable()
	if err == nil {
		exeDir := filepath.Dir(exe)
		localBridge := filepath.Join(exeDir, "bridge")
		if fi, err2 := os.Stat(localBridge); err2 == nil && fi.IsDir() {
			return localBridge
		}
		parentBridge := filepath.Join(filepath.Dir(exeDir), "bridge")
		if fi, err2 := os.Stat(parentBridge); err2 == nil && fi.IsDir() {
			return parentBridge
		}
		return localBridge
	}
	return fallback
}

func DetectDoubaoPaths() (exePath, userDataPath, bridgeDataPath string) {
	localApp := os.Getenv("LOCALAPPDATA")
	exeCandidates := []string{
		`D:\DoubaoWork\app\DoubaoWork.exe`,
		`C:\DoubaoWork\app\DoubaoWork.exe`,
		`E:\DoubaoWork\app\DoubaoWork.exe`,
		`F:\DoubaoWork\app\DoubaoWork.exe`,
	}
	if localApp != "" {
		exeCandidates = append(exeCandidates,
			filepath.Join(localApp, "Programs", "DoubaoWork", "app", "DoubaoWork.exe"),
			filepath.Join(localApp, "DoubaoWork", "app", "DoubaoWork.exe"),
		)
	}
	if pf := os.Getenv("ProgramFiles"); pf != "" {
		exeCandidates = append(exeCandidates, filepath.Join(pf, "DoubaoWork", "app", "DoubaoWork.exe"))
	}
	for _, c := range exeCandidates {
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			exePath = c
			break
		}
	}
	if exePath == "" {
		exePath = `D:\DoubaoWork\app\DoubaoWork.exe`
	}

	if localApp != "" {
		ud := filepath.Join(localApp, "DoubaoWork", "User Data")
		userDataPath = ud
		bridgeDataPath = filepath.Join(localApp, "DoubaoWork", "BridgeUserData")
	}
	return
}

func normalizeWinLinkTarget(p string) string {
	p = strings.TrimSpace(p)
	p = strings.TrimPrefix(p, `\??\`)
	p = strings.TrimPrefix(p, `\\?\`)
	return filepath.Clean(p)
}

func CheckJunction(bridgeDir, targetDir string) (exists bool, valid bool, detail string) {
	bridgeDir = strings.TrimSpace(bridgeDir)
	targetDir = strings.TrimSpace(targetDir)
	if bridgeDir == "" {
		return false, false, "未配置路径"
	}
	if _, err := os.Lstat(bridgeDir); err != nil {
		return false, false, "尚未创建"
	}
	actual, err := os.Readlink(bridgeDir)
	if err != nil {
		return true, false, "已存在普通目录（非联接）"
	}
	cleanActual := normalizeWinLinkTarget(actual)
	cleanTarget := normalizeWinLinkTarget(targetDir)
	if targetDir != "" && strings.EqualFold(cleanActual, cleanTarget) {
		return true, true, "已联接 -> " + cleanActual
	}
	return true, false, "指向其他位置: " + cleanActual
}

func CreateOrVerifyJunction(bridgeDir, targetDir string) error {
	bridgeDir = strings.TrimSpace(bridgeDir)
	targetDir = strings.TrimSpace(targetDir)
	if bridgeDir == "" || targetDir == "" {
		return errors.New("原始目录与联接目录均不能为空")
	}
	fiTarget, err := os.Stat(targetDir)
	if err != nil || !fiTarget.IsDir() {
		return fmt.Errorf("原始 User Data 目录不存在: %s", targetDir)
	}
	exists, valid, detail := CheckJunction(bridgeDir, targetDir)
	if valid {
		return nil
	}
	if exists {
		// Only auto-remove if it's an old junction or an empty directory.
		if _, linkErr := os.Readlink(bridgeDir); linkErr == nil {
			if err := os.Remove(bridgeDir); err != nil {
				return fmt.Errorf("移除旧联接失败 (%s): %w", detail, err)
			}
		} else {
			entries, _ := os.ReadDir(bridgeDir)
			if len(entries) > 0 {
				return fmt.Errorf("目录 %s 已存在且非空（%s），请先手动处理", bridgeDir, detail)
			}
			if err := os.Remove(bridgeDir); err != nil {
				return err
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(bridgeDir), 0o755); err != nil {
		return err
	}
	cmd := exec.Command("cmd", "/c", "mklink", "/J", bridgeDir, targetDir)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mklink /J 失败: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	_, ok, d := CheckJunction(bridgeDir, targetDir)
	if !ok {
		return fmt.Errorf("联接创建后校验未通过: %s", d)
	}
	return nil
}

func IsPortListening(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func LaunchDoubaoCDP(exePath, bridgeDir string, port int) error {
	exePath = strings.TrimSpace(exePath)
	bridgeDir = strings.TrimSpace(bridgeDir)
	if port <= 0 {
		port = 9223
	}
	if fi, err := os.Stat(exePath); err != nil || fi.IsDir() {
		return fmt.Errorf("未找到 DoubaoWork.exe: %s", exePath)
	}
	if _, err := os.Lstat(bridgeDir); err != nil {
		return fmt.Errorf("联接目录不存在，请先创建 Junction: %s", bridgeDir)
	}
	if IsPortListening(fmt.Sprintf("127.0.0.1:%d", port)) {
		return fmt.Errorf("端口 %d 已在运行中，无需重复启动", port)
	}
	cmd := exec.Command(
		exePath,
		"--user-data-dir="+bridgeDir,
		fmt.Sprintf("--remote-debugging-port=%d", port),
		"--remote-allow-origins=*",
	)
	cmd.Dir = filepath.Dir(exePath)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func CreateDoubaoShortcut(exePath, bridgeDir string, port int) (string, error) {
	exePath = strings.TrimSpace(exePath)
	bridgeDir = strings.TrimSpace(bridgeDir)
	if port <= 0 {
		port = 9223
	}
	if exePath == "" || bridgeDir == "" {
		return "", errors.New("请先填写 DoubaoWork.exe 与 BridgeUserData 路径")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	lnkPath := filepath.Join(home, "Desktop", "豆包工作版(桥接模式).lnk")
	args := fmt.Sprintf(`--user-data-dir="%s" --remote-debugging-port=%d --remote-allow-origins=*`, bridgeDir, port)
	escPS := func(s string) string { return strings.ReplaceAll(s, `'`, `''`) }
	ps := fmt.Sprintf(
		`$s = (New-Object -ComObject WScript.Shell).CreateShortcut('%s'); $s.TargetPath = '%s'; $s.Arguments = '%s'; $s.WorkingDirectory = '%s'; $s.IconLocation = '%s,0'; $s.Save()`,
		escPS(lnkPath), escPS(exePath), escPS(args), escPS(filepath.Dir(exePath)), escPS(exePath),
	)
	cmd := exec.Command("powershell.exe", "-NoProfile", "-Command", ps)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("生成快捷方式失败: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	return lnkPath, nil
}

func DetectTraePaths() string {
	localApp := os.Getenv("LOCALAPPDATA")
	pf := os.Getenv("ProgramFiles")
	exeCandidates := []string{
		`E:\Programs\Trae CN\Trae CN.exe`,
		`D:\Programs\Trae CN\Trae CN.exe`,
		`C:\Programs\Trae CN\Trae CN.exe`,
	}
	if localApp != "" {
		exeCandidates = append(exeCandidates,
			filepath.Join(localApp, "Programs", "Trae CN", "Trae CN.exe"),
			filepath.Join(localApp, "Trae CN", "Trae CN.exe"),
		)
	}
	if pf != "" {
		exeCandidates = append(exeCandidates, filepath.Join(pf, "Trae CN", "Trae CN.exe"))
	}
	for _, c := range exeCandidates {
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return c
		}
	}
	return `E:\Programs\Trae CN\Trae CN.exe`
}

func LaunchTraeCDP(exePath string, port int) error {
	exePath = strings.TrimSpace(exePath)
	if port <= 0 {
		port = 9224
	}
	if fi, err := os.Stat(exePath); err != nil || fi.IsDir() {
		return fmt.Errorf("未找到 Trae CN.exe: %s", exePath)
	}
	if IsPortListening(fmt.Sprintf("127.0.0.1:%d", port)) {
		return fmt.Errorf("端口 %d 已在运行中，无需重复启动", port)
	}
	cmd := exec.Command(
		exePath,
		fmt.Sprintf("--remote-debugging-port=%d", port),
		"--remote-allow-origins=*",
	)
	cmd.Dir = filepath.Dir(exePath)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func CreateTraeShortcut(exePath string, port int) (string, error) {
	exePath = strings.TrimSpace(exePath)
	if port <= 0 {
		port = 9224
	}
	if exePath == "" {
		return "", errors.New("请先填写 Trae CN.exe 路径")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	lnkPath := filepath.Join(home, "Desktop", "Trae CN(桥接模式).lnk")
	args := fmt.Sprintf(`--remote-debugging-port=%d --remote-allow-origins=*`, port)
	escPS := func(s string) string { return strings.ReplaceAll(s, `'`, `''`) }
	ps := fmt.Sprintf(
		`$s = (New-Object -ComObject WScript.Shell).CreateShortcut('%s'); $s.TargetPath = '%s'; $s.Arguments = '%s'; $s.WorkingDirectory = '%s'; $s.IconLocation = '%s,0'; $s.Save()`,
		escPS(lnkPath), escPS(exePath), escPS(args), escPS(filepath.Dir(exePath)), escPS(exePath),
	)
	cmd := exec.Command("powershell.exe", "-NoProfile", "-Command", ps)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("生成快捷方式失败: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	return lnkPath, nil
}

func OpenFolderInExplorer(dir string) {
	if strings.TrimSpace(dir) == "" {
		return
	}
	cmd := exec.Command("explorer.exe", dir)
	_ = cmd.Start()
}

func OpenFileWithDefault(path string) {
	if strings.TrimSpace(path) == "" {
		return
	}
	cmd := exec.Command("cmd", "/c", "start", "", path)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	_ = cmd.Start()
}
