// Copyright (C) 2025-2026, Hanzo AI Inc. All rights reserved.
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

package main

import "syscall"

func statFS(path string) (used, total uint64, ok bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, false
	}
	bsize := uint64(st.Bsize)
	totalAll := st.Blocks * bsize
	free := st.Bfree * bsize
	avail := st.Bavail * bsize
	if free > totalAll {
		free = totalAll
	}
	used = totalAll - free
	// Match df(1) usable-space denominator (used + avail) so ext4 root-reserved
	// blocks don't under-report disk utilization vs NodeDiskCriticalBareMetal85.
	usable := used + avail
	if usable == 0 {
		usable = totalAll
	}
	return used, usable, true
}
