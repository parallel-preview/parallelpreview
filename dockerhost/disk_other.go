//go:build !unix

package dockerhost

func diskInfo(string) DiskInfo { return DiskInfo{} }
