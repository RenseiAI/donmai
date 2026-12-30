package processgroup

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"
	"syscall"
)

func readMembers(group int) ([]member, error) {
	return procMembers(group, procPIDs, func(pid int) ([]byte, error) {
		return os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	}, syscall.Getpgid)
}

func procPIDs() ([]int, error) {
	proc, err := os.Open("/proc")
	if err != nil {
		return nil, err
	}
	defer func() { _ = proc.Close() }()
	names, err := proc.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, name := range names {
		if pid, err := strconv.Atoi(name); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

// procMembers picks the group's processes out of /proc. A process whose status
// cannot be read is left out only when the kernel says that it has ended or
// is in another group.
func procMembers(group int, listPIDs func() ([]int, error), readStat func(int) ([]byte, error), getpgid func(int) (int, error)) ([]member, error) {
	pids, err := listPIDs()
	if err != nil {
		return nil, err
	}
	var members []member
	for _, pid := range pids {
		stat, err := readStat(pid)
		if err != nil {
			other, groupErr := getpgid(pid)
			if errors.Is(groupErr, syscall.ESRCH) || (groupErr == nil && other != group) {
				continue
			}
			return nil, errors.Join(err, groupErr)
		}
		m, pgid, err := parseStat(pid, stat)
		if err != nil {
			return nil, err
		}
		if pgid == group {
			members = append(members, m)
		}
	}
	return members, nil
}

// parseStat reads "pid (name) state ppid pgrp ... num_threads ...". The name
// can hold spaces and parentheses, so the fields start after the last one. A
// process whose main thread has ended also has state Z while its other threads
// run on, so it has exited only when no other thread is left.
func parseStat(pid int, stat []byte) (m member, pgid int, err error) {
	const state, parent, group, threads = 0, 1, 2, 17
	fields := bytes.Fields(stat[bytes.LastIndexByte(stat, ')')+1:])
	if len(fields) <= threads {
		return member{}, 0, fmt.Errorf("process %d has a malformed status", pid)
	}
	ppid, parentErr := strconv.Atoi(string(fields[parent]))
	pgid, groupErr := strconv.Atoi(string(fields[group]))
	running, threadsErr := strconv.Atoi(string(fields[threads]))
	if err := errors.Join(parentErr, groupErr, threadsErr); err != nil {
		return member{}, 0, fmt.Errorf("process %d has a malformed status: %w", pid, err)
	}
	return member{pid: pid, ppid: ppid, zombie: string(fields[state]) == "Z" && running <= 1}, pgid, nil
}
