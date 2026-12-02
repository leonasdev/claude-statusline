//go:build windows

package main

import (
	"os"
	"strings"
	"syscall"
	"unsafe"
)

// Windows implementations of the platform hooks: termWidth, ccStartUnix,
// ccEnviron. Stdlib syscall + kernel32 only, to stay dependency-free.

var (
	kernel32                       = syscall.NewLazyDLL("kernel32.dll")
	procGetConsoleScreenBufferInfo = kernel32.NewProc("GetConsoleScreenBufferInfo")
	procAttachConsole              = kernel32.NewProc("AttachConsole")
	procFreeConsole                = kernel32.NewProc("FreeConsole")
	procGetConsoleWindow           = kernel32.NewProc("GetConsoleWindow")
)

// processQueryLimitedInformation is PROCESS_QUERY_LIMITED_INFORMATION, enough
// for GetProcessTimes; not exported by syscall.
const processQueryLimitedInformation = 0x1000

type winCoord struct{ X, Y int16 }

type winSmallRect struct{ Left, Top, Right, Bottom int16 }

type consoleScreenBufferInfo struct {
	Size              winCoord
	CursorPosition    winCoord
	Attributes        uint16
	Window            winSmallRect
	MaximumWindowSize winCoord
}

// consoleWidth returns the visible column count of the console this process
// is attached to, or 0. CONOUT$ is opened explicitly because CC pipes our
// stdout, so the std handles are not console handles.
func consoleWidth() int {
	f, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
	if err != nil {
		return 0
	}
	defer f.Close()
	var info consoleScreenBufferInfo
	r, _, _ := procGetConsoleScreenBufferInfo.Call(f.Fd(), uintptr(unsafe.Pointer(&info)))
	if r == 0 {
		return 0
	}
	return int(info.Window.Right-info.Window.Left) + 1
}

type winProc struct {
	ppid uint32
	exe  string
}

// processTable snapshots every running process as pid → {ppid, exe name}.
func processTable() map[uint32]winProc {
	snap, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer syscall.CloseHandle(snap)
	table := map[uint32]winProc{}
	var e syscall.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	for err = syscall.Process32First(snap, &e); err == nil; err = syscall.Process32Next(snap, &e) {
		table[e.ProcessID] = winProc{ppid: e.ParentProcessID, exe: syscall.UTF16ToString(e.ExeFile[:])}
	}
	return table
}

// ancestors returns up to max ancestor pids, nearest first, starting at our
// parent. Typical chain: claude.exe → bash.exe (Git Bash runs the command)
// → statusline.exe.
func ancestors(table map[uint32]winProc, max int) []uint32 {
	var out []uint32
	pid := uint32(os.Getppid())
	for i := 0; i < max && pid != 0; i++ {
		p, ok := table[pid]
		if !ok {
			break
		}
		out = append(out, pid)
		pid = p.ppid
	}
	return out
}

// visibleConsoleWidth is consoleWidth, but only for a console that has a
// window (a real one, or ConPTY's pseudo window). CC spawns the statusline
// with CREATE_NO_WINDOW, which hands it a fresh hidden console at the default
// 120 columns; GetConsoleWindow returns NULL for that one.
func visibleConsoleWidth() int {
	if hwnd, _, _ := procGetConsoleWindow.Call(); hwnd == 0 {
		return 0
	}
	return consoleWidth()
}

// termWidth returns the terminal column count. COLUMNS (CC sets it on every
// spawn) is authoritative. The console walk is only the fallback for manual
// runs or a CC that doesn't set it: our own console is usually the hidden one
// CC created, as is the intermediate bash.exe's, so detach and attach to each
// ancestor's console in turn until one has a window — claude.exe's console is
// the terminal it draws in. AttachConsole fails while still attached, hence
// the FreeConsole first.
func termWidth() int {
	if w := parseColumns(os.Getenv("COLUMNS")); w > 0 {
		return w
	}
	if w := visibleConsoleWidth(); w > 0 {
		return w
	}
	procFreeConsole.Call()
	for _, pid := range ancestors(processTable(), 6) {
		if r, _, _ := procAttachConsole.Call(uintptr(pid)); r == 0 {
			continue
		}
		w := visibleConsoleWidth()
		procFreeConsole.Call()
		if w > 0 {
			return w
		}
	}
	return 0
}

// ccPID returns the pid of the claude.exe owning this statusline, or 0.
// npm installs run under node.exe and are not recognized.
func ccPID() int {
	table := processTable()
	for _, pid := range ancestors(table, 6) {
		if strings.EqualFold(table[pid].exe, "claude.exe") {
			return int(pid)
		}
	}
	return 0
}

// ccStartUnix returns the creation time (unix seconds) of the owning
// claude.exe, or 0 if it can't be determined.
func ccStartUnix() int64 {
	pid := ccPID()
	if pid <= 0 {
		return 0
	}
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		return 0
	}
	defer syscall.CloseHandle(h)
	var created, exited, kernel, user syscall.Filetime
	if err := syscall.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return 0
	}
	return created.Nanoseconds() / 1e9
}

// ccEnviron returns nil: another process's environment on Windows is only
// reachable by walking its PEB with ReadProcessMemory (undocumented layout),
// so WORK-badge detection is own-env only here, like macOS.
func ccEnviron() []byte {
	return nil
}
