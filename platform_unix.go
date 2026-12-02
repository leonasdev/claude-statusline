//go:build !windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"unsafe"
)

// Unix (Linux + macOS) implementations of the platform hooks: termWidth,
// ccStartUnix, ccEnviron. Linux reads procfs; macOS has no procfs, so the
// terminal-width walk falls back to ps(1) and the procfs-only hooks degrade
// to "unknown" (0 / nil).

// ccPID returns the pid of the claude process owning this statusline, found
// by walking the parent tree. Returns 0 if it can't be determined.
func ccPID() int {
	pid := os.Getppid()
	for i := 0; i < 6 && pid > 1; i++ {
		comm, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
		if err != nil {
			return 0
		}
		exe, _ := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
		if strings.TrimSpace(string(comm)) == "claude" || strings.Contains(exe, "/claude/") {
			return pid
		}
		pid = readPPID(pid)
	}
	return 0
}

// ccStartUnix returns the start time (unix seconds) of the claude process
// owning this statusline, or 0 if it can't be determined.
func ccStartUnix() int64 {
	if pid := ccPID(); pid > 0 {
		return processStartUnix(pid)
	}
	return 0
}

// processStartUnix converts /proc/<pid>/stat starttime (clock ticks since
// boot, USER_HZ=100) plus /proc/stat btime into wall-clock unix seconds.
func processStartUnix(pid int) int64 {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	ticks := parseStarttimeTicks(string(stat))
	sys, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0
	}
	btime := parseBtime(string(sys))
	if ticks <= 0 || btime <= 0 {
		return 0
	}
	return btime + ticks/100
}

// widthFromPath ioctls TIOCGWINSZ on the given path and returns col, or 0.
func widthFromPath(p string) int {
	f, err := os.Open(p)
	if err != nil {
		return 0
	}
	defer f.Close()
	var ws struct {
		Row, Col, Xpixel, Ypixel uint16
	}
	_, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		f.Fd(),
		syscall.TIOCGWINSZ,
		uintptr(unsafe.Pointer(&ws)),
	)
	if errno != 0 {
		return 0
	}
	return int(ws.Col)
}

// widthFromProcFD walks fd 0/1/2 of pid looking for a TTY symlink target,
// then queries its size.
func widthFromProcFD(pid int) int {
	for _, fd := range []string{"0", "1", "2"} {
		target, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/%s", pid, fd))
		if err != nil {
			continue
		}
		if strings.HasPrefix(target, "/dev/pts/") || target == "/dev/tty" {
			if w := widthFromPath(target); w > 0 {
				return w
			}
		}
	}
	return 0
}

// readPPID parses /proc/<pid>/status for the PPid: field.
func readPPID(pid int) int {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "PPid:") {
			var ppid int
			fmt.Sscanf(line, "PPid: %d", &ppid)
			return ppid
		}
	}
	return 0
}

// psPidTTY is the no-procfs (macOS) equivalent of readPPID+widthFromProcFD:
// one ps(1) call yields both the parent pid and the controlling terminal.
func psPidTTY(pid int) (ppid int, ttyPath string) {
	out, err := exec.Command("ps", "-o", "ppid=,tty=", "-p", fmt.Sprintf("%d", pid)).Output()
	if err != nil {
		return 0, ""
	}
	return parsePSPidTTY(string(out))
}

// termWidth returns the terminal column count. COLUMNS (CC sets it on every
// spawn) is authoritative; the rest is the fallback for manual runs or a CC
// that doesn't set it. CC ≥2.1.139 often spawns the statusline subprocess via
// setsid (no controlling TTY), so /dev/tty fails; then walk the parent
// process tree until we find one holding a TTY (typically CC itself), and
// ioctl that. On Linux the walk reads /proc; where there is no procfs (macOS)
// it shells out to ps(1) per ancestor.
func termWidth() int {
	if w := parseColumns(os.Getenv("COLUMNS")); w > 0 {
		return w
	}
	if w := widthFromPath("/dev/tty"); w > 0 {
		return w
	}
	pid := os.Getppid()
	for i := 0; i < 6 && pid > 1; i++ {
		if w := widthFromProcFD(pid); w > 0 {
			return w
		}
		if next := readPPID(pid); next > 0 {
			pid = next
			continue
		}
		ppid, ttyPath := psPidTTY(pid)
		if ttyPath != "" {
			if w := widthFromPath(ttyPath); w > 0 {
				return w
			}
		}
		pid = ppid
	}
	return 0
}

// ccEnviron returns the NUL-separated exec-time environment of the owning
// claude process from /proc/<pid>/environ, or nil if unavailable (no procfs,
// pid not found).
func ccEnviron() []byte {
	pid := ccPID()
	if pid <= 0 {
		return nil
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		return nil
	}
	return data
}
