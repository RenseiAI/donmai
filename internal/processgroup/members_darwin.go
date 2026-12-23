package processgroup

import "golang.org/x/sys/unix"

// darwinZombie is SZOMB from <sys/proc.h>.
const darwinZombie = 5

// readMembers asks the kernel for the group's processes, whichever user owns
// them.
func readMembers(group int) ([]member, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", group)
	if err != nil {
		return nil, err
	}
	var members []member
	for _, p := range procs {
		if int(p.Eproc.Pgid) == group {
			members = append(members, member{
				pid: int(p.Proc.P_pid), ppid: int(p.Eproc.Ppid), zombie: p.Proc.P_stat == darwinZombie,
			})
		}
	}
	return members, nil
}
