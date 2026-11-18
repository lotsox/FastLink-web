//go:build windows

package clientimport

import (
	"fmt"
	"syscall"
	"unsafe"
)

var (
	crypt32               = syscall.NewLazyDLL("crypt32.dll")
	kernel32              = syscall.NewLazyDLL("kernel32.dll")
	procCryptUnprotect    = crypt32.NewProc("CryptUnprotectData")
	procLocalFree         = kernel32.NewProc("LocalFree")
)

type dataBlob struct {
	size uint32
	ptr  *byte
}

// DPAPIUnprotect 用当前用户凭据解密 DPAPI 保护的二进制
func DPAPIUnprotect(in []byte) ([]byte, error) {
	if len(in) == 0 {
		return nil, fmt.Errorf("空数据")
	}
	inBlob := dataBlob{size: uint32(len(in)), ptr: &in[0]}
	var outBlob dataBlob
	r, _, err := procCryptUnprotect.Call(
		uintptr(unsafe.Pointer(&inBlob)),
		0, 0, 0, 0,
		0, // CRYPTPROTECT_UI_FORBIDDEN 之类标志按需
		uintptr(unsafe.Pointer(&outBlob)),
	)
	if r == 0 {
		return nil, fmt.Errorf("CryptUnprotectData 失败: %v", err)
	}
	// 必须在 LocalFree 之前把数据拷出来，否则调用方读到的是已释放内存
	out := make([]byte, outBlob.size)
	copy(out, unsafe.Slice(outBlob.ptr, outBlob.size))
	procLocalFree.Call(uintptr(unsafe.Pointer(outBlob.ptr)))
	return out, nil
}
