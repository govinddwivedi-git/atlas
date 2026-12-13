package main

import (
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
)

// Meta describes where and on what code a run happened, so every number can be
// traced to a reproducible setup.
type Meta struct {
	Time        string            `json:"time_utc"`
	GoVersion   string            `json:"go_version"`
	GOOS        string            `json:"goos"`
	GOARCH      string            `json:"goarch"`
	NumCPU      int               `json:"num_cpu"`
	CPUModel    string            `json:"cpu_model"`
	RAMBytes    uint64            `json:"ram_bytes"`
	GitCommit   string            `json:"git_commit"`
	GitDirty    bool              `json:"git_dirty"` // tracked files differ from the commit
	DataSHA256  map[string]string `json:"dataset_file_sha256"`
	ArchiveSHA  string            `json:"dataset_archive_sha256,omitempty"`
	CommandLine []string          `json:"command_line"`
}

func gitOutput(args ...string) (string, bool) {
	out, err := exec.Command("git", args...).Output()
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(out)), true
}

func gitInfo() (commit string, dirty bool) {
	commit, ok := gitOutput("rev-parse", "HEAD")
	if !ok {
		return "unknown", false
	}
	// Untracked files are ignored on purpose: results/ is untracked while a
	// run writes into it. Source changes are tracked files.
	status, _ := gitOutput("status", "--porcelain", "--untracked-files=no")
	return commit, status != ""
}

var (
	machineOnce sync.Once
	machineCPU  string
	machineRAM  uint64
)

// machineInfo is cached: on Windows it shells out to PowerShell (seconds).
func machineInfo() (string, uint64) {
	machineOnce.Do(func() { machineCPU, machineRAM = readMachineInfo() })
	return machineCPU, machineRAM
}

func readMachineInfo() (cpu string, ram uint64) {
	switch runtime.GOOS {
	case "windows":
		cpu = powershell("(Get-CimInstance Win32_Processor | Select-Object -First 1).Name")
		ram, _ = strconv.ParseUint(powershell("(Get-CimInstance Win32_ComputerSystem).TotalPhysicalMemory"), 10, 64)
	case "linux":
		if b, err := os.ReadFile("/proc/cpuinfo"); err == nil {
			for _, line := range strings.Split(string(b), "\n") {
				if strings.HasPrefix(line, "model name") {
					cpu = strings.TrimSpace(line[strings.Index(line, ":")+1:])
					break
				}
			}
		}
		if b, err := os.ReadFile("/proc/meminfo"); err == nil {
			for _, line := range strings.Split(string(b), "\n") {
				if strings.HasPrefix(line, "MemTotal:") {
					f := strings.Fields(line)
					if kb, err := strconv.ParseUint(f[1], 10, 64); err == nil {
						ram = kb * 1024
					}
					break
				}
			}
		}
	}
	if cpu == "" {
		cpu = "unknown"
	}
	return cpu, ram
}

func powershell(script string) string {
	out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
