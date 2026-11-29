//go:build windows

package autostart

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 管理员自启 = 管理员执行这个 exe。放在普通用户可写的目录里，
// 普通用户替换 exe 就等于拿到管理员权限，这种安装位置必须拒绝。
func TestCanUseElevatedAutostartRejectsWritableDir(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "RoutePilot.exe")
	if err := os.WriteFile(exe, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}

	err := CanUseElevatedAutostart(exe)
	if err == nil {
		t.Fatal("用户目录（普通用户可写）下的程序不得创建管理员自启")
	}
	if !strings.Contains(err.Error(), "Program Files") {
		t.Fatalf("错误信息应引导用户安装到 Program Files，实际: %v", err)
	}
}

// Set(elevated=true) 在安装目录可写时必须回退到普通 Run 项，
// 并且把"为什么不建计划任务"写进返回错误里。
func TestSetElevatedFallsBackWhenInstallDirWritable(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if CanUseElevatedAutostart(exe) == nil {
		t.Skipf("测试程序位于可信目录（%s），无法构造可写安装目录场景", filepath.Dir(exe))
	}

	var writes int
	withAutostartHooks(t,
		func() (taskState, error) { return taskNotFound, nil },
		func() error { writes++; return nil },
		func() {},
	)

	err = Set(true, true)
	if err == nil {
		t.Fatal("安装目录可写时必须报错，不能静默创建管理员任务")
	}
	if !strings.Contains(err.Error(), "管理员自启") {
		t.Fatalf("错误信息应说明管理员自启未创建，实际: %v", err)
	}
	if writes != 1 {
		t.Fatalf("应回退写入且只写一次普通自启，实际 %d 次", writes)
	}
}

// 任务 XML 不能放回 %TEMP%：公共可写目录 + 可预测文件名 = 可替换。
func TestTaskXMLDirNotInPublicTemp(t *testing.T) {
	dir, err := taskXMLDir()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(filepath.Clean(dir), filepath.Clean(cfg)+string(os.PathSeparator)) {
		t.Fatalf("任务 XML 目录应位于用户配置目录下，实际 %q", dir)
	}
	if strings.EqualFold(filepath.Base(filepath.Dir(dir)), "Temp") {
		t.Fatalf("任务 XML 不得放在 Temp 目录，实际 %q", dir)
	}
}
