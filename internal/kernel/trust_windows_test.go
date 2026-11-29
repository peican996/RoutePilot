//go:build windows

package kernel

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakePE 造一个刚好能通过 validatePE 的最小 PE：
// MZ 头 + e_lfanew + "PE\0\0"签名。tag 只用来看内容是否被替换。
func makeTestPE(tag string) []byte {
	b := make([]byte, 0x200)
	copy(b, "MZ")
	binary.LittleEndian.PutUint32(b[0x3c:0x40], 0x80)
	copy(b[0x80:], []byte{'P', 'E', 0, 0})
	copy(b[0x100:], tag)
	return b
}

// 普通用户目录一定可写，这是"自定义内核不可信"判定的基准事实。
func TestDirWritableByNonAdminOnUserTempDir(t *testing.T) {
	dir := t.TempDir()
	writable, err := DirWritableByNonAdmin(dir)
	if err != nil {
		t.Fatalf("判定用户临时目录权限不应失败: %v", err)
	}
	if !writable {
		t.Fatal("当前用户的临时目录可被该用户改写，必须判定为可写")
	}
}

// 提权进程 + 可写 bin 目录：磁盘上的自定义内核不予采用，
// 必须清掉标记并回退内置内核（返回 error 会让 Boot 直接失败）。
func TestEnsureBinaryRejectsCustomCoreInWritableDir(t *testing.T) {
	dataDir := t.TempDir()
	binDir := filepath.Join(dataDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if writable, err := DirWritableByNonAdmin(binDir); err != nil || !writable {
		t.Skipf("测试环境目录不可由普通用户改写（writable=%v err=%v），无法验证回退", writable, err)
	}

	custom := makeTestPE("CUSTOM-CORE")
	target := filepath.Join(binDir, "mihomo.exe")
	if err := os.WriteFile(target, custom, 0o755); err != nil {
		t.Fatal(err)
	}
	mark := filepath.Join(binDir, coreCustomMark)
	if err := os.WriteFile(mark, []byte("2026-01-01T00:00:00Z"), 0o644); err != nil {
		t.Fatal(err)
	}

	orig := isElevated
	isElevated = func() bool { return true }
	t.Cleanup(func() { isElevated = orig })

	m := NewManager(dataDir)
	embedded := makeTestPE("EMBEDDED-CORE")
	got, err := m.EnsureBinary(embedded)
	if err != nil {
		t.Fatalf("回退必须是静默降级，不能返回 error: %v", err)
	}
	if got != target {
		t.Fatalf("可执行路径应指向内置内核重建的文件，实际 %q", got)
	}
	if m.ExePath() != target {
		t.Fatalf("exePath 应更新为 %q，实际 %q", target, m.ExePath())
	}
	onDisk, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(onDisk, embedded) {
		t.Fatal("可写目录里的自定义内核必须被内置内核覆盖")
	}
	if _, err := os.Stat(mark); !os.IsNotExist(err) {
		t.Fatalf("升级标记应被删除，实际 stat err=%v", err)
	}
	if !strings.Contains(m.Logs.Dump(), "已回退内置内核") {
		t.Fatalf("回退应留下可排查的日志，实际日志: %s", m.Logs.Dump())
	}
}

// 未提权时执行用户可改写的内核没有权限提升，行为不能变：
// 磁盘版本仍然保留（否则用户每次开机都会被"打回内置"）。
func TestEnsureBinaryKeepsCustomCoreWhenNotElevated(t *testing.T) {
	dataDir := t.TempDir()
	binDir := filepath.Join(dataDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	custom := makeTestPE("CUSTOM-CORE")
	target := filepath.Join(binDir, "mihomo.exe")
	if err := os.WriteFile(target, custom, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, coreCustomMark), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	orig := isElevated
	isElevated = func() bool { return false }
	t.Cleanup(func() { isElevated = orig })

	m := NewManager(dataDir)
	got, err := m.EnsureBinary(makeTestPE("EMBEDDED-CORE"))
	if err != nil {
		t.Fatalf("未提权时不应报错: %v", err)
	}
	if got != target {
		t.Fatalf("应继续使用磁盘内核，实际 %q", got)
	}
	onDisk, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(onDisk, custom) {
		t.Fatal("未提权时不应覆盖用户的自定义内核")
	}
}

// 附属文件写不进去时必须拒绝启动，而不是带着旧/缺失的 wintun.dll 硬起。
func TestStartRefusedWhenAuxWriteFails(t *testing.T) {
	dataDir := t.TempDir()
	// 用同名目录顶住写入：os.WriteFile 到目录必然失败。
	if err := os.MkdirAll(filepath.Join(dataDir, "wintun.dll"), 0o755); err != nil {
		t.Fatal(err)
	}

	m := NewManager(dataDir)
	m.EnsureAux(map[string][]byte{"wintun.dll": []byte("not-a-real-dll")})

	err := m.Start(filepath.Join(dataDir, "config.yaml"))
	if err == nil {
		t.Fatal("附属文件写入失败时 Start 必须拒绝启动")
	}
	if !strings.Contains(err.Error(), "附属文件写入失败") {
		t.Fatalf("错误信息应说明是附属文件问题，实际: %v", err)
	}
	if st := m.Status().State; st != StateStopped {
		t.Fatalf("拒启不应改变内核状态，实际 %s", st)
	}
}

// 写失败后修好目录重新释放，Start 不应再被旧的失败记录挡住。
func TestStartClearsAuxErrorAfterSuccessfulEnsure(t *testing.T) {
	dataDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataDir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(dataDir, "wintun.dll")
	if err := os.MkdirAll(blocker, 0o755); err != nil {
		t.Fatal(err)
	}
	m := NewManager(dataDir)
	m.EnsureAux(map[string][]byte{"wintun.dll": []byte("v1")})
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	m.EnsureAux(map[string][]byte{"wintun.dll": []byte("v1")})

	m.mu.Lock()
	auxErr := m.auxErr
	m.mu.Unlock()
	if auxErr != nil {
		t.Fatalf("成功释放后应清空失败记录，实际 %v", auxErr)
	}
}
