package sessionshim

import "golang.org/x/sys/unix"

func kernelBootUUID() string {
	id, _ := unix.Sysctl("kern.bootsessionuuid")
	return id
}
