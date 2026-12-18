//go:build windows

package main

import "syscall"

// longPath は 8.3 形式の短いパス(H29B5~1.NAK など)を長い形式に直す。
// Claude Code は作業フォルダと lock ファイルの workspaceFolders を比べるため。
func longPath(p string) string {
	src, err := syscall.UTF16PtrFromString(p)
	if err != nil {
		return p
	}
	buf := make([]uint16, 1024)
	n, err := syscall.GetLongPathName(src, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || int(n) > len(buf) {
		return p
	}
	return syscall.UTF16ToString(buf[:n])
}
