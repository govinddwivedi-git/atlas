// Package runinfo describes where and on what code a measurement ran, so that
// every number can be traced to a reproducible setup.
package runinfo

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Info is embedded in every result file.
type Info struct {
	Time        string   `json:"time_utc"`
	GoVersion   string   `json:"go_version"`
	GOOS        string   `json:"goos"`
	GOARCH      string   `json:"goarch"`
	NumCPU      int      `json:"num_cpu"`
	CPUModel    string   `json:"cpu_model"`
	RAMBytes    uint64   `json:"ram_bytes"`
	GitCommit   string   `json:"git_commit"`
	GitDirty    bool     `json:"git_dirty"` // tracked files differ from the commit
	CommandLine []string `json:"command_line"`
}

// Collect gathers the information for the current process.
func Collect() Info {
	cpu, ram := machineInfo()
	commit, dirty := gitInfo()
	return Info{
		Time: time.Now().UTC().Format(time.RFC3339), GoVersion: runtime.Version(),
		GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, NumCPU: runtime.NumCPU(),
		CPUModel: cpu, RAMBytes: ram, GitCommit: commit, GitDirty: dirty,
		CommandLine: os.Args,
	}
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

// WriteReport writes v as indented JSON to dir/prefix_<UTC time>.json and
// returns the path. It never overwrites: if the name is taken (two reports in
// the same second) a numeric suffix is added, so no result is ever lost.
func WriteReport(dir, prefix string, v any) (string, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	stamp := time.Now().UTC().Format("20060102T150405Z")
	for n := 1; ; n++ {
		name := fmt.Sprintf("%s_%s.json", prefix, stamp)
		if n > 1 {
			name = fmt.Sprintf("%s_%s_%d.json", prefix, stamp, n)
		}
		path := filepath.Join(dir, name)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		_, werr := f.Write(b)
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		return path, werr
	}
}
