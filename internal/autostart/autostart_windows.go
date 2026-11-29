//go:build windows

package autostart

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"html"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"routepilot/internal/kernel"
)

const (
	runKey  = `Software\Microsoft\Windows\CurrentVersion\Run`
	appName = "RoutePilot"

	// 管理员自启的计划任务名。用计划任务而不是 Run 键，才能带
	// HighestAvailable 权限静默启动，TUN 模式开机后不用再手动提权。
	taskName = "RoutePilot"
)

// legacyAppNames 是旧版本的启动项名（产品改过两次名）。要顺手清掉，
// 否则注册表里会留一条指向新路径但叫旧名字的僵尸启动项。
var legacyAppNames = []string{"NexusLink", "ProxDeck"}

// taskState 是计划任务查询的三态结果。
// 查询失败（权限不足、schtasks 异常）绝不能等同于"不存在"：
// 否则任务真实存在时会再写一份 Run 项，导致登录时双实例启动。
type taskState int

const (
	taskUnknown taskState = iota
	taskNotFound
	taskPresent
)

// 以下三个是测试注入点。生产环境分别指向真实实现；
// 测试用它们模拟"计划任务查询权限不足"等故障，且不触碰真实注册表。
var (
	queryTask      = queryTaskState
	writeRunValue  = setRunValue
	deleteRunValue = removeRunValue
)

// classifyTaskQuery 把 schtasks 的查询结果归类为三态。
// 非零退出既可能是"任务不存在"，也可能是权限不足，必须看输出区分。
func classifyTaskQuery(out []byte, err error) (taskState, error) {
	if err == nil {
		return taskPresent, nil
	}
	// schtasks 的错误文案是本地化的，且按系统 ANSI 代码页输出——中文 Windows
	// 上是 GBK。直接拿 UTF-8 的「找不到」去匹配永远命中不了，于是"任务不存在"
	// 被误判成"查询失败"，自启升级到计划任务这一步就永远失败。
	// 两份候选都试：先 UTF-8（英文系统/已是 UTF-8），再按系统代码页解一次。
	candidates := []string{strings.ToLower(string(out))}
	if alt := strings.ToLower(ansiDecode(out)); alt != candidates[0] {
		candidates = append(candidates, alt)
	}
	for _, msg := range candidates {
		switch {
		case strings.Contains(msg, "cannot find"),
			strings.Contains(msg, "找不到"),
			strings.Contains(msg, "does not exist"),
			strings.Contains(msg, "not exist"):
			return taskNotFound, nil
		}
	}
	return taskUnknown, fmt.Errorf("查询计划任务 %s 失败: %v（%s）", taskName, err, strings.TrimSpace(ansiDecode(out)))
}

var procMultiByteToWideChar = windows.NewLazySystemDLL("kernel32.dll").NewProc("MultiByteToWideChar")

// ansiDecode 是分类函数用的解码入口，抽成变量便于测试固定代码页。
var ansiDecode = decodeANSIToUTF8

// decodeANSIToUTF8 把子进程输出从系统 ANSI 代码页转成 UTF-8。
// CP_ACP(0) 跟随系统区域设置：中文系统即 GBK，英文系统即 CP1252。
func decodeANSIToUTF8(b []byte) string {
	return decodeCodePage(b, 0)
}

// decodeCodePage 按指定代码页解码（0 = CP_ACP）。
// 已经是合法 UTF-8 的内容原样返回，避免二次转换把文字搞乱。
func decodeCodePage(b []byte, cp uint32) string {
	if len(b) == 0 {
		return ""
	}
	if utf8.Valid(b) {
		return string(b)
	}
	n, _, _ := procMultiByteToWideChar.Call(uintptr(cp), 0,
		uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), 0, 0)
	if n == 0 {
		return string(b)
	}
	buf := make([]uint16, n)
	if r, _, _ := procMultiByteToWideChar.Call(uintptr(cp), 0,
		uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)),
		uintptr(unsafe.Pointer(&buf[0])), uintptr(n)); r == 0 {
		return string(b)
	}
	return windows.UTF16ToString(buf)
}

// queryTaskState 查询管理员自启计划任务的状态。
func queryTaskState() (taskState, error) {
	cmd := exec.Command("schtasks", "/Query", "/TN", taskName)
	out, err := cmd.CombinedOutput()
	return classifyTaskQuery(out, err)
}

// Enabled 检查是否已经配置了开机启动（普通 Run 项或管理员计划任务）。
func Enabled() bool {
	if runValueExists() {
		return true
	}
	st, err := queryTask()
	if err != nil {
		// 无法确认时按"可能已启用"处理，避免界面谎报关闭。
		return true
	}
	return st == taskPresent
}

// Set 配置开机启动。
//
// elevated=false 时只能写 HKCU Run：启动后是普通权限，TUN 仍需要手动提权。
// elevated=true 时创建 HighestAvailable 的计划任务，开机静默以管理员运行；
// 创建失败会回退到 Run 项并返回错误，至少保留普通自启。
func Set(enable bool, elevated bool) error {
	st, qerr := queryTask()
	if qerr != nil {
		// 状态未知时不做任何会新增启动项的操作，宁可报错也不能造成双实例。
		if !enable {
			deleteRunValue()
		}
		return qerr
	}

	if !enable {
		deleteRunValue()
		if st == taskPresent {
			if err := deleteTask(); err != nil {
				return fmt.Errorf("关闭管理员自启失败（需要管理员权限）: %w", err)
			}
		}
		return nil
	}

	if elevated {
		if st == taskPresent {
			deleteRunValue()
			return nil
		}
		// 计划任务以 HighestAvailable 运行，等于"管理员执行这个 exe"。
		// 目录普通用户能写，就等于给自己留了一条稳定的本地提权路径，
		// 这种任务宁可不建：回退到普通自启并说明原因。
		if err := elevatedAutostartAllowed(); err != nil {
			fallback := writeRunValue()
			if fallback != nil {
				return fmt.Errorf("%v，普通自启也失败: %w", err, fallback)
			}
			return fmt.Errorf("%v，已回退为普通自启", err)
		}
		if err := createTask(); err != nil {
			fallback := writeRunValue()
			if fallback != nil {
				return fmt.Errorf("创建管理员自启失败，普通自启也失败: %v / %w", err, fallback)
			}
			return fmt.Errorf("创建管理员自启失败，已回退为普通自启: %w", err)
		}
		deleteRunValue()
		return nil
	}

	// 非管理员：保持原有免 UAC 的 Run 自启。但如果此前提权时建过
	// 计划任务，两者并存会导致登录时双实例、每次开机弹"已经在运行"。
	// 计划任务只有管理员能删，这里如实报错引导用户走提权路径，
	// 绝不能静默再写一份 Run 项让坏状态固化。
	if st == taskPresent {
		return fmt.Errorf("检测到管理员自启的计划任务：请以管理员身份运行本程序后再切换自启方式，否则会双实例启动")
	}
	return writeRunValue()
}

// UpgradeIfElevated 在管理员进程里把已有的 Run 自启升级为计划任务。
// 只应在确认当前进程已提权时调用；失败时保留原 Run 项。
func UpgradeIfElevated() error {
	st, err := queryTask()
	if err != nil {
		return err
	}
	if st == taskNotFound && runValueExists() {
		// 与 Set 相同的判定：开机时的自动升级不能绕过这条限制，
		// 否则把软件装在用户目录的人一样会得到一条提权任务。
		if err := elevatedAutostartAllowed(); err != nil {
			return err
		}
		if err := createTask(); err != nil {
			return err
		}
	}
	// 无论任务是刚建的还是早已存在，都要收敛掉 Run 项：
	// 两者并存会双实例启动，这个错误状态不能自我延续。
	deleteRunValue()
	return nil
}

func runValueExists() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	if v, _, err := k.GetStringValue(appName); err == nil && v != "" {
		return true
	}
	// 旧名字的启动项也算"开着"，否则升级后用户会看到开关被莫名关掉
	for _, legacy := range legacyAppNames {
		if v, _, err := k.GetStringValue(legacy); err == nil && v != "" {
			return true
		}
	}
	return false
}

func setRunValue() error {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()

	// 清理旧名字的启动项，避免两个同名程序同时自启
	for _, legacy := range legacyAppNames {
		_ = k.DeleteValue(legacy)
	}

	exe, err := os.Executable()
	if err != nil {
		return err
	}
	// 路径可能含空格，必须加引号，否则 Windows 会截断。
	return k.SetStringValue(appName, `"`+exe+`"`)
}

func removeRunValue() {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if err != nil {
		return
	}
	defer k.Close()
	_ = k.DeleteValue(appName)
	for _, legacy := range legacyAppNames {
		_ = k.DeleteValue(legacy)
	}
}

// CanUseElevatedAutostart 判断该可执行文件是否适合创建管理员计划任务。
//
// 计划任务以 HighestAvailable 运行，等价于"管理员执行这个 exe"。
// 若 exe 所在目录可被普通用户改写，别人替换 exe 后下次登录就是管理员代码，
// 因此这种安装位置不允许创建管理员自启（普通 Run 项不受影响）。
// 判定出错时同样拒绝：宁可退回普通自启，也不留一条无法确认的提权路径。
func CanUseElevatedAutostart(exe string) error {
	writable, err := kernel.DirWritableByNonAdmin(filepath.Dir(exe))
	if err != nil {
		return fmt.Errorf("无法确认程序目录是否可被普通用户改写（%v），不能创建管理员自启，请安装到 Program Files", err)
	}
	if writable {
		return fmt.Errorf("程序位于可被普通用户改写的目录，不能创建管理员自启，请安装到 Program Files")
	}
	return nil
}

// elevatedAutostartAllowed 对当前进程的可执行文件做上述判定。
func elevatedAutostartAllowed() error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("获取程序路径失败: %w", err)
	}
	return CanUseElevatedAutostart(exe)
}

// taskXMLDir 是计划任务 XML 的临时目录。
// 不再用 %TEMP%：那里是全局可写、名字可预测的公共场地，
// 文件一旦被同用户进程替换，提权后的 schtasks 就会执行别人的命令。
func taskXMLDir() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("获取用户配置目录失败: %w", err)
	}
	return filepath.Join(base, appName, "autostart-xml"), nil
}

func createTask() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	xmlData, err := taskXML(exe)
	if err != nil {
		return err
	}

	dir, err := taskXMLDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("创建任务定义目录失败: %w", err)
	}

	nameBytes := make([]byte, 8)
	if _, err := rand.Read(nameBytes); err != nil {
		return err
	}
	name := filepath.Join(dir, "task-"+hex.EncodeToString(nameBytes)+".xml")

	// 直接用 CreateFile 建文件，并在整个 schtasks 期间持有句柄。
	// 共享模式只给 FILE_SHARE_READ：
	//   - schtasks 以只读方式打开不受影响；
	//   - 其他进程想写或删除会因共享冲突失败，无法在读取前替换内容。
	// 句柄自始至终不关闭，也就不存在"写完→重新打开"之间的替换窗口。
	pathPtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(
		pathPtr,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ,
		nil,
		windows.CREATE_NEW,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return fmt.Errorf("创建任务定义文件失败: %w", err)
	}
	f := os.NewFile(uintptr(h), name)
	cleanup := func() {
		if f != nil {
			_ = f.Close()
			f = nil
		}
		_ = os.Remove(name)
	}
	defer cleanup()

	if _, err := f.Write(xmlData); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}

	out, runErr := exec.Command("schtasks", "/Create", "/TN", taskName, "/XML", name, "/F").CombinedOutput()
	// 先关句柄再删文件：Windows 上被打开的只读共享句柄会阻止删除。
	_ = f.Close()
	f = nil
	_ = os.Remove(name)
	if runErr != nil {
		return fmt.Errorf("%v: %s", runErr, bytes.TrimSpace(out))
	}
	return nil
}

func deleteTask() error {
	out, err := exec.Command("schtasks", "/Delete", "/TN", taskName, "/F").CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, bytes.TrimSpace(out))
	}
	return nil
}

// taskXML 生成计划任务定义。用 XML 而不是 schtasks /TR 参数，
// 避免安装路径带空格时的命令行引号问题。
// schtasks 要求 XML 是 UTF-16 LE（带 BOM）。
func taskXML(exe string) ([]byte, error) {
	return taskXMLWithRunLevel(exe, "HighestAvailable")
}

func taskXMLWithRunLevel(exe, runLevel string) ([]byte, error) {
	u, err := user.Current()
	if err != nil {
		return nil, err
	}
	userID := html.EscapeString(u.Username)
	command := html.EscapeString(exe)

	text := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <Description>RoutePilot 开机自启（管理员）</Description>
  </RegistrationInfo>
  <Triggers>
    <LogonTrigger>
      <Enabled>true</Enabled>
      <UserId>%s</UserId>
    </LogonTrigger>
  </Triggers>
  <Principals>
    <Principal id="Author">
      <UserId>%s</UserId>
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>%s</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <AllowStartOnDemand>true</AllowStartOnDemand>
    <Enabled>true</Enabled>
    <Hidden>false</Hidden>
    <RunOnlyIfIdle>false</RunOnlyIfIdle>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <Priority>7</Priority>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>%s</Command>
    </Exec>
  </Actions>
</Task>`, userID, userID, runLevel, command)

	var buf bytes.Buffer
	// UTF-16 LE BOM
	buf.Write([]byte{0xFF, 0xFE})
	for _, r := range utf16.Encode([]rune(text)) {
		if err := binary.Write(&buf, binary.LittleEndian, r); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}
