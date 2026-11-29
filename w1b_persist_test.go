package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"routepilot/internal/kernel"
)

// ---------- C7 / W1-B：事务与持久化 ----------
//
// 全部走 fakeRegistry 与临时目录，不触碰真实注册表与 %APPDATA%。

func w1bService(t *testing.T, fake *fakeRegistry) *CoreService {
	t.Helper()
	old := getDataDirOverride()
	setDataDirOverride(t.TempDir())
	t.Cleanup(func() { setDataDirOverride(old) })

	svc := NewCoreService()
	svc.sys = fake.ops()
	svc.elevated = func() bool { return true }
	svc.kernelRunningFn = func() bool { return true }
	svc.mixedPort = 17890
	return svc
}

func w1bReadAppState(t *testing.T) appState {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dataDir(), appStateFile))
	if err != nil {
		t.Fatalf("读取 app-state 失败: %v", err)
	}
	var st appState
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatalf("解析 app-state 失败: %v", err)
	}
	return st
}

// B-1：准备段（关闭系统代理 + 落盘快照）之后内核消失。
// 绝不能继续提交 tunOn=true——那会留下"无内核 + 代理已关 + TUN 显示开启"
// 的终态，并且用户再开系统代理会被 TUN 检查拒绝。
func TestTUNEnableWithKernelGoneDoesNotCommit(t *testing.T) {
	fake := &fakeRegistry{server: "127.0.0.1:7897", enabled: true, override: "user-bypass"}
	svc := w1bService(t, fake)

	// 首次（setTUN 入口的前置检查）说内核还在，之后一律说已停止，
	// 精确模拟"准备段执行期间内核退出"。
	var calls int32
	svc.kernelRunningFn = func() bool { return atomic.AddInt32(&calls, 1) == 1 }

	var restartCalls int
	err := svc.setTUN(true, func() error { restartCalls++; return nil })
	if err == nil {
		t.Fatal("内核已停止时必须返回错误，而不是提交 tunOn")
	}
	if !strings.Contains(err.Error(), "TUN 切换已取消") {
		t.Fatalf("错误信息应说明切换已取消，实际 %v", err)
	}
	if restartCalls != 0 {
		t.Fatalf("内核已不在，不应再调用重启，实际调用 %d 次", restartCalls)
	}

	if svc.TUNState() {
		t.Fatal("内核已停止时绝不能提交 tunOn=true")
	}
	svc.mu.RLock()
	changing, proxyOn, bk := svc.tunChanging, svc.proxyOn, svc.backup
	svc.mu.RUnlock()
	if changing {
		t.Fatal("失败后必须清除 tunChanging，否则后续 TUN 操作全被拒绝")
	}
	if proxyOn || bk.Saved {
		t.Fatalf("撤销准备段后不应再声称系统代理由本程序接管: proxyOn=%v backup=%+v", proxyOn, bk)
	}

	// 注册表必须回到用户原始配置，不能停在准备段关掉的状态。
	if !fake.enabled || fake.server != "127.0.0.1:7897" || fake.override != "user-bypass" {
		t.Fatalf("注册表必须回滚到用户原始配置: %+v", fake)
	}

	st := w1bReadAppState(t)
	if st.TUN || st.ProxyOn || st.TunProxyPending {
		t.Fatalf("落盘状态必须一致（TUN 关、代理关、无待恢复）: %+v", st)
	}
}

// B-2：接管系统代理必须先把 Pending 备份落盘，再改注册表。
// 否则"注册表已指向死端口、磁盘没有还原依据"的崩溃窗口无法恢复。
func TestProxyTakeoverPersistsBeforeEnable(t *testing.T) {
	// 阶段一：Enable 失败。调用 Enable 的那一刻，proxy.json 必须已经
	// 存在且 Pending=true；失败后必须回滚注册表并清掉这份半成品备份。
	fake := &fakeRegistry{server: "127.0.0.1:7897", enabled: false, override: "user-bypass"}
	svc := w1bService(t, fake)
	fake.failEnable = true

	var seenAtEnable *proxyBackup
	fake.enableHook = func() {
		bk, err := readProxyState()
		if err != nil {
			t.Errorf("Enable 时读取 proxy.json 失败: %v", err)
			return
		}
		seenAtEnable = &bk
	}

	if err := svc.SetSystemProxy(true); err == nil {
		t.Fatal("Enable 失败时必须返回错误")
	}
	if seenAtEnable == nil {
		t.Fatal("Enable 之前必须先落盘备份，实际没读到 proxy.json")
	}
	if !seenAtEnable.Saved || !seenAtEnable.Pending {
		t.Fatalf("接管中落盘的备份必须是 Pending 状态: %+v", *seenAtEnable)
	}
	if seenAtEnable.PendingServer != "127.0.0.1:7897" {
		t.Fatalf("PendingServer 必须记录接管前的注册表地址: %+v", *seenAtEnable)
	}

	// 回滚：注册表恢复原样，半成品备份被清掉，内存状态不变。
	if fake.enabled || fake.server != "127.0.0.1:7897" || fake.override != "user-bypass" {
		t.Fatalf("接管失败必须回滚注册表: %+v", fake)
	}
	after, err := readProxyState()
	if err != nil {
		t.Fatalf("读取 proxy.json 失败: %v", err)
	}
	if after.Saved && after.Pending {
		t.Fatalf("接管失败后不能留下 Pending 备份（UI 会一直报上次恢复未完成）: %+v", after)
	}
	svc.mu.RLock()
	proxyOn := svc.proxyOn
	svc.mu.RUnlock()
	if proxyOn {
		t.Fatal("接管失败后 proxyOn 必须为 false")
	}

	// 阶段二：成功接管。落盘备份的 Pending 必须被清掉，地址为用户原值。
	fake2 := &fakeRegistry{server: "127.0.0.1:7897", enabled: false, override: "user-bypass"}
	svc2 := w1bService(t, fake2)
	var pendingDuringEnable bool
	fake2.enableHook = func() {
		bk, err := readProxyState()
		if err != nil {
			t.Errorf("Enable 时读取 proxy.json 失败: %v", err)
			return
		}
		pendingDuringEnable = bk.Saved && bk.Pending
	}
	if err := svc2.SetSystemProxy(true); err != nil {
		t.Fatalf("正常接管不应失败: %v", err)
	}
	if !pendingDuringEnable {
		t.Fatal("改注册表之前必须先落盘 Pending 备份")
	}
	final, err := readProxyState()
	if err != nil {
		t.Fatalf("读取 proxy.json 失败: %v", err)
	}
	if !final.Saved || final.Pending {
		t.Fatalf("接管成功后备份必须保留且不带 Pending: %+v", final)
	}
	if final.Addr != "127.0.0.1:17890" || final.Server != "127.0.0.1:7897" {
		t.Fatalf("最终备份内容不对: %+v", final)
	}
}

// B-3：目标文件被独占打开时，atomicWriteFile 必须重试；最终失败要给出
// 可读原因（含路径与"占用"），而不是把底层 ERROR_SHARING_VIOLATION 原样抛出。
func TestAtomicWriteRetriesOnShareViolation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app-state.json")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	// share=0：任何其他打开/重命名都会被拒绝，模拟杀毒软件持有文件。
	h, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("独占打开目标文件失败: %v", err)
	}

	start := time.Now()
	writeErr := atomicWriteFile(path, []byte("new"), 0o600)
	elapsed := time.Since(start)
	_ = windows.CloseHandle(h)

	if writeErr == nil {
		t.Fatal("文件被独占时写入必须失败")
	}
	if !strings.Contains(writeErr.Error(), path) || !strings.Contains(writeErr.Error(), "占用") {
		t.Fatalf("错误信息必须包含路径与占用提示，实际 %v", writeErr)
	}
	// 50/100/200ms 三次退避，总耗时必然 >= 350ms。
	if elapsed < 300*time.Millisecond {
		t.Fatalf("必须重试后才放弃，实际只用了 %v", elapsed)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "old" {
		t.Fatalf("失败时目标文件必须保持原内容: %q %v", b, err)
	}

	// 占用解除后同一份数据必须能写进去。
	if err := atomicWriteFile(path, []byte("new"), 0o600); err != nil {
		t.Fatalf("占用解除后应写入成功: %v", err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "new" {
		t.Fatalf("内容未更新: %q %v", b, err)
	}
}

// B-5：上次迁移在中途被杀，留下"正式目录缺文件 + 无 .migrated 标记"。
// 下次启动必须补齐缺失文件、不覆盖已有文件，并最终写下标记、删除旧目录。
func TestMigrateResumesAfterPartialCopy(t *testing.T) {
	base := t.TempDir()

	oldBase := userConfigDir
	userConfigDir = func() (string, error) { return base, nil }
	t.Cleanup(func() { userConfigDir = oldBase })

	oldDir := filepath.Join(base, "ProxDeck")
	newDir := filepath.Join(base, dataDirName)
	for _, d := range []string{oldDir, filepath.Join(oldDir, "bin"), newDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p, s string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(oldDir, "a.txt"), "legacy-a")
	write(filepath.Join(oldDir, "c.txt"), "legacy-c")
	write(filepath.Join(oldDir, "bin", "b.txt"), "legacy-b")
	// 正式目录里已有上次复制过来的 a.txt，且内容更新：绝不能被旧值覆盖。
	write(filepath.Join(newDir, "a.txt"), "keep-me")

	// 上次中断留下的临时目录必须被清理。
	staleTmp := filepath.Join(base, dataDirName+".tmp-123456")
	if err := os.MkdirAll(staleTmp, 0o755); err != nil {
		t.Fatal(err)
	}

	svc := w1bService(t, &fakeRegistry{})
	svc.migrateDataDir()

	if b, err := os.ReadFile(filepath.Join(newDir, "a.txt")); err != nil || string(b) != "keep-me" {
		t.Fatalf("已有文件不得被覆盖: %q %v", b, err)
	}
	for _, rel := range []string{"c.txt", filepath.Join("bin", "b.txt")} {
		if b, err := os.ReadFile(filepath.Join(newDir, rel)); err != nil || len(b) == 0 {
			t.Fatalf("缺失文件未补齐 %s: %v", rel, err)
		}
	}
	if _, err := os.Stat(filepath.Join(newDir, dataDirMigratedMarker)); err != nil {
		t.Fatalf("迁移完成后必须写 .migrated 标记: %v", err)
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("全部补齐后应删除旧目录，实际 %v", err)
	}
	if _, err := os.Stat(staleTmp); !os.IsNotExist(err) {
		t.Fatalf("残留临时目录应被清理，实际 %v", err)
	}

	// 第二次运行必须幂等：有标记直接跳过，不改动任何内容。
	if b, err := os.ReadFile(filepath.Join(newDir, "c.txt")); err != nil || string(b) != "legacy-c" {
		t.Fatalf("内容异常: %q %v", b, err)
	}
	svc.migrateDataDir()
	if b, err := os.ReadFile(filepath.Join(newDir, "c.txt")); err != nil || string(b) != "legacy-c" {
		t.Fatalf("重复运行不应改动内容: %q %v", b, err)
	}
}

// B-5 补充：没有旧目录时不应误创建正式目录，但正式目录已存在时要补标记，
// 避免每次启动都重复扫描旧目录名。
func TestMigrateMarksExistingDirWithoutLegacy(t *testing.T) {
	base := t.TempDir()
	oldBase := userConfigDir
	userConfigDir = func() (string, error) { return base, nil }
	t.Cleanup(func() { userConfigDir = oldBase })

	newDir := filepath.Join(base, dataDirName)
	if err := os.MkdirAll(newDir, 0o755); err != nil {
		t.Fatal(err)
	}
	svc := w1bService(t, &fakeRegistry{})
	svc.migrateDataDir()
	if _, err := os.Stat(filepath.Join(newDir, dataDirMigratedMarker)); err != nil {
		t.Fatalf("已存在的正式目录应补 .migrated 标记: %v", err)
	}
}

// B-3 补充：saveAppState 落盘失败必须让用户看到一次，而不是只写 debug.log；
// 同一轮持续失败不能重复刷屏。
func TestSaveAppStateWarnsOnceOnFailure(t *testing.T) {
	svc := w1bService(t, &fakeRegistry{})

	origWriter := appStateWriter
	t.Cleanup(func() { appStateWriter = origWriter })
	appStateWriter = func(string, []byte, os.FileMode) error { return os.ErrPermission }

	svc.saveAppState()
	svc.saveAppState()
	svc.saveAppState()

	svc.mu.RLock()
	bootErr := svc.bootErr
	svc.mu.RUnlock()
	if strings.Count(bootErr, "配置保存失败") != 1 {
		t.Fatalf("同一轮失败只应提示一次，实际 %q", bootErr)
	}

	// 恢复后再次失败应重新提示（新的一轮）。
	appStateWriter = origWriter
	svc.saveAppState()
	appStateWriter = func(string, []byte, os.FileMode) error { return errors.New("disk full") }
	svc.saveAppState()
	svc.mu.RLock()
	bootErr = svc.bootErr
	svc.mu.RUnlock()
	if strings.Count(bootErr, "配置保存失败") != 2 {
		t.Fatalf("成功一次后再次失败应重新提示，实际 %q", bootErr)
	}
}

// B-4：cachedVersion 的 HTTP 请求必须在锁外进行（不在锁内阻塞调用者），且同一时间只有一个
// 请求在飞（其余调用立即拿旧值），失败后进入退避窗口不再穿透。
func TestCachedVersionDoesNotBlockOnLock(t *testing.T) {
	var reqs int32
	var failMode atomic.Bool
	started := make(chan struct{}, 1)
	release := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&reqs, 1)
		if failMode.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		started <- struct{}{}
		<-release
		_, _ = w.Write([]byte(`{"version":"v-test"}`))
	}))
	defer srv.Close()

	svc := w1bService(t, &fakeRegistry{})
	svc.api = kernel.NewClient(strings.TrimPrefix(srv.URL, "http://"), "")

	first := make(chan string, 1)
	go func() { first <- svc.cachedVersion() }()
	<-started

	// 第一个请求还被服务端扣着：第二个调用必须立刻返回（旧值），
	// 不能排队等锁，否则内核僵死时全部 Status 调用者一起卡 2 秒。
	second := make(chan string, 1)
	go func() { second <- svc.cachedVersion() }()
	select {
	case <-second:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("并发调用被 in-flight 请求阻塞，说明网络 I/O 仍在锁内")
	}
	close(release)
	if got := <-first; got != "v-test" {
		t.Fatalf("首次请求应缓存版本号，实际 %q", got)
	}
	if n := atomic.LoadInt32(&reqs); n != 1 {
		t.Fatalf("并发穿透必须被合并成 1 次请求，实际 %d 次", n)
	}
	if got := svc.cachedVersion(); got != "v-test" {
		t.Fatalf("缓存命中应返回版本号，实际 %q", got)
	}

	// 失败退避：命中缓存后清空，请求失败一次，窗口内不再打服务端。
	failMode.Store(true)
	svc.clearVersionCache()
	if got := svc.cachedVersion(); got != "" {
		t.Fatalf("失败时应返回空版本，实际 %q", got)
	}
	before := atomic.LoadInt32(&reqs)
	for i := 0; i < 3; i++ {
		if got := svc.cachedVersion(); got != "" {
			t.Fatalf("退避窗口内应返回空版本，实际 %q", got)
		}
	}
	if after := atomic.LoadInt32(&reqs); after != before {
		t.Fatalf("退避窗口内不得再请求 /version，实际多发了 %d 次", after-before)
	}
}
