//go:build windows

package kernel

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"

	"routepilot/internal/elevate"
)

// isElevated 是测试注入点，生产环境固定指向 elevate.IsElevated。
// 提权与否决定了"执行用户可改写的二进制"到底有没有权限提升：
// 低权限进程跑自己的文件只是普通用户代码，提权进程跑它就变成了本地提权。
var isElevated = elevate.IsElevated

// writeRightsMask 是"能改写目录内容"的访问权限位集合。
//
// FILE_ADD_FILE 与 FILE_WRITE_DATA 同值（0x2），
// FILE_ADD_SUBDIRECTORY 与 FILE_APPEND_DATA 同值（0x4）。
// 只要命中其一，持有者就能新建/覆盖目录里的文件，也就是能换掉内核。
const writeRightsMask = windows.FILE_WRITE_DATA |
	windows.FILE_APPEND_DATA |
	windows.GENERIC_WRITE |
	windows.GENERIC_ALL

// DirWritableByNonAdmin 判断目录是否可被"非管理员"改写。
//
// 语义是保守的：无法判定时返回 (true, err)，调用方应当按"可写"处理。
// 判定依据是 DACL 里授予下列主体的写权限：
//   - Everyone / Authenticated Users / Builtin\Users（任何普通用户）
//   - 当前进程用户（同一用户的非提权进程即可写入，这正是提权的入口）
//
// 另外，目录属主天然拥有 WRITE_DAC，所以属主命中上述主体时同样视为可写。
// 继承专用 ACE（INHERIT_ONLY_ACE）只作用于子对象，不参与本目录判定。
func DirWritableByNonAdmin(dir string) (bool, error) {
	sd, err := windows.GetNamedSecurityInfo(
		dir,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION,
	)
	if err != nil {
		return true, fmt.Errorf("读取目录安全描述符失败: %w", err)
	}
	if sd == nil {
		// 没有安全描述符等于不做访问限制。
		return true, nil
	}

	// 宽松主体集合：命中任意一个都说明"普通用户能写"。
	wide := make([]*windows.SID, 0, 4)
	// 注意：CreateWellKnownSid 返回的 SID 分配在 Go 堆上，
	// 不能交给 FreeSid（LocalFree）释放，否则会破坏堆。
	for _, t := range []windows.WELL_KNOWN_SID_TYPE{
		windows.WinWorldSid,
		windows.WinAuthenticatedUserSid,
		windows.WinBuiltinUsersSid,
	} {
		sid, err := windows.CreateWellKnownSid(t)
		if err != nil {
			continue
		}
		wide = append(wide, sid)
	}
	// 拿不到自己的 SID 时继续用组主体判定：少一条依据，但不放宽结论。
	if self, err := currentUserSID(); err == nil {
		wide = append(wide, self)
	}
	if len(wide) == 0 {
		return true, fmt.Errorf("无法获取用于判定的主体 SID")
	}

	if owner, _, err := sd.Owner(); err == nil && owner != nil {
		for _, w := range wide {
			if windows.EqualSid(owner, w) {
				return true, nil
			}
		}
	}

	dacl, _, err := sd.DACL()
	if err != nil {
		return true, fmt.Errorf("读取目录 DACL 失败: %w", err)
	}
	if dacl == nil {
		// DACL 为空即"所有人完全访问"，是最典型的可写目录。
		return true, nil
	}

	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return true, fmt.Errorf("读取目录 ACE 失败: %w", err)
		}
		if ace == nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			continue
		}
		if ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 {
			continue
		}
		if ace.Mask&writeRightsMask == 0 {
			continue
		}
		// ACE 里的 SID 紧跟在 ACE_HEADER + ACCESS_MASK 之后。
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		for _, w := range wide {
			if windows.EqualSid(sid, w) {
				return true, nil
			}
		}
	}
	return false, nil
}

// currentUserSID 返回当前进程令牌所属用户的 SID。
// 调用方只在判定期间使用，返回的 SID 由进程令牌缓冲持有，无需释放。
func currentUserSID() (*windows.SID, error) {
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return nil, err
	}
	defer token.Close()
	tu, err := token.GetTokenUser()
	if err != nil {
		return nil, err
	}
	return tu.User.Sid, nil
}
