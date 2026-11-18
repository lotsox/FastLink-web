//go:build !windows

package clientimport

import "fmt"

// DPAPIUnprotect Windows 专有，其他平台不支持
func DPAPIUnprotect(in []byte) ([]byte, error) {
	return nil, fmt.Errorf("当前平台不支持 DPAPI，请在 Windows 上运行导入")
}
