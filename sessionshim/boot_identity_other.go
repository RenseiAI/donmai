//go:build !linux && !darwin

package sessionshim

func kernelBootUUID() string { return "" }
