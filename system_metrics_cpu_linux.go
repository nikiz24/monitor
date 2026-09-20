//go:build linux

package monitor

import (
	"math"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

type systemReadFile func(string) ([]byte, error)

type cpuQuotaResult struct {
	cores     float64
	found     bool
	unlimited bool
}

type cgroupCPULocations struct {
	v2Max    string
	v1Quota  string
	v1Period string
}

type cgroupMount struct {
	root         string
	mountPoint   string
	fsType       string
	superOptions string
}

func platformProcessCPUSeconds() (float64, error) {
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		return 0, err
	}
	return timevalSeconds(usage.Utime) + timevalSeconds(usage.Stime), nil
}

func timevalSeconds(value syscall.Timeval) float64 {
	return float64(value.Sec) + float64(value.Usec)/1e6
}

func platformProcessCPULimitCores() float64 {
	return readProcessCPULimitCores(os.ReadFile, runtime.GOMAXPROCS(0))
}

func readProcessCPULimitCores(readFile systemReadFile, gomaxprocs int) float64 {
	fallback := float64(gomaxprocs)
	if fallback <= 0 {
		fallback = 1
	}

	locations := discoverCgroupCPULocations(readFile)
	v2Candidates := uniqueStrings(locations.v2Max, "/sys/fs/cgroup/cpu.max")
	for _, cpuMaxPath := range v2Candidates {
		result := readCgroupV2CPUQuota(readFile, cpuMaxPath)
		if result.found {
			if result.unlimited {
				return fallback
			}
			return result.cores
		}
	}

	v1Candidates := [][2]string{
		{locations.v1Quota, locations.v1Period},
		{"/sys/fs/cgroup/cpu/cpu.cfs_quota_us", "/sys/fs/cgroup/cpu/cpu.cfs_period_us"},
		{"/sys/fs/cgroup/cpu,cpuacct/cpu.cfs_quota_us", "/sys/fs/cgroup/cpu,cpuacct/cpu.cfs_period_us"},
		{"/sys/fs/cgroup/cpuacct,cpu/cpu.cfs_quota_us", "/sys/fs/cgroup/cpuacct,cpu/cpu.cfs_period_us"},
	}
	seen := make(map[[2]string]struct{}, len(v1Candidates))
	for _, candidate := range v1Candidates {
		if candidate[0] == "" || candidate[1] == "" {
			continue
		}
		if _, exists := seen[candidate]; exists {
			continue
		}
		seen[candidate] = struct{}{}
		result := readCgroupV1CPUQuota(readFile, candidate[0], candidate[1])
		if result.found {
			if result.unlimited {
				return fallback
			}
			return result.cores
		}
	}
	return fallback
}

func readCgroupV2CPUQuota(readFile systemReadFile, cpuMaxPath string) cpuQuotaResult {
	data, err := readFile(cpuMaxPath)
	if err != nil {
		return cpuQuotaResult{}
	}
	fields := strings.Fields(string(data))
	if len(fields) != 2 {
		return cpuQuotaResult{}
	}
	period, err := strconv.ParseFloat(fields[1], 64)
	if err != nil || period <= 0 || math.IsNaN(period) || math.IsInf(period, 0) {
		return cpuQuotaResult{}
	}
	if fields[0] == "max" {
		return cpuQuotaResult{found: true, unlimited: true}
	}
	quota, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || quota <= 0 || math.IsNaN(quota) || math.IsInf(quota, 0) {
		return cpuQuotaResult{}
	}
	return cpuQuotaResult{cores: quota / period, found: true}
}

func readCgroupV1CPUQuota(readFile systemReadFile, quotaPath, periodPath string) cpuQuotaResult {
	quotaData, err := readFile(quotaPath)
	if err != nil {
		return cpuQuotaResult{}
	}
	quota, err := strconv.ParseFloat(strings.TrimSpace(string(quotaData)), 64)
	if err != nil || math.IsNaN(quota) || math.IsInf(quota, 0) {
		return cpuQuotaResult{}
	}
	if quota <= 0 {
		return cpuQuotaResult{found: true, unlimited: true}
	}
	periodData, err := readFile(periodPath)
	if err != nil {
		return cpuQuotaResult{}
	}
	period, err := strconv.ParseFloat(strings.TrimSpace(string(periodData)), 64)
	if err != nil || period <= 0 || math.IsNaN(period) || math.IsInf(period, 0) {
		return cpuQuotaResult{}
	}
	return cpuQuotaResult{cores: quota / period, found: true}
}

func discoverCgroupCPULocations(readFile systemReadFile) cgroupCPULocations {
	cgroupData, err := readFile("/proc/self/cgroup")
	if err != nil {
		return cgroupCPULocations{}
	}
	mountInfoData, err := readFile("/proc/self/mountinfo")
	if err != nil {
		return cgroupCPULocations{}
	}

	v2Path, v1CPUPath := parseCgroupCPUPaths(string(cgroupData))
	mounts := parseCgroupMounts(string(mountInfoData))
	var locations cgroupCPULocations
	for _, mount := range mounts {
		switch {
		case locations.v2Max == "" && v2Path != "" && mount.fsType == "cgroup2":
			if directory, ok := resolveCgroupDirectory(mount, v2Path); ok {
				locations.v2Max = filepath.Join(directory, "cpu.max")
			}
		case locations.v1Quota == "" && v1CPUPath != "" && mount.fsType == "cgroup" && csvContains(mount.superOptions, "cpu"):
			if directory, ok := resolveCgroupDirectory(mount, v1CPUPath); ok {
				locations.v1Quota = filepath.Join(directory, "cpu.cfs_quota_us")
				locations.v1Period = filepath.Join(directory, "cpu.cfs_period_us")
			}
		}
	}
	return locations
}

func parseCgroupCPUPaths(data string) (v2Path, v1CPUPath string) {
	for _, line := range strings.Split(data, "\n") {
		fields := strings.SplitN(strings.TrimSpace(line), ":", 3)
		if len(fields) != 3 {
			continue
		}
		if fields[0] == "0" && fields[1] == "" {
			v2Path = fields[2]
			continue
		}
		if csvContains(fields[1], "cpu") {
			v1CPUPath = fields[2]
		}
	}
	return v2Path, v1CPUPath
}

func parseCgroupMounts(data string) []cgroupMount {
	var mounts []cgroupMount
	for _, line := range strings.Split(data, "\n") {
		sections := strings.SplitN(strings.TrimSpace(line), " - ", 2)
		if len(sections) != 2 {
			continue
		}
		left := strings.Fields(sections[0])
		right := strings.Fields(sections[1])
		if len(left) < 5 || len(right) < 3 {
			continue
		}
		mounts = append(mounts, cgroupMount{
			root:         unescapeProcPath(left[3]),
			mountPoint:   unescapeProcPath(left[4]),
			fsType:       right[0],
			superOptions: right[2],
		})
	}
	return mounts
}

func resolveCgroupDirectory(mount cgroupMount, memberPath string) (string, bool) {
	root := path.Clean(mount.root)
	member := path.Clean(memberPath)
	var relative string
	switch {
	case root == "/":
		relative = strings.TrimPrefix(member, "/")
	case member == root:
		relative = ""
	case strings.HasPrefix(member, root+"/"):
		relative = strings.TrimPrefix(member, root+"/")
	default:
		return "", false
	}
	return filepath.Join(mount.mountPoint, filepath.FromSlash(relative)), true
}

func csvContains(values, want string) bool {
	for _, value := range strings.Split(values, ",") {
		if value == want {
			return true
		}
	}
	return false
}

func uniqueStrings(values ...string) []string {
	seen := make(map[string]struct{}, len(values))
	unique := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		unique = append(unique, value)
	}
	return unique
}

func unescapeProcPath(value string) string {
	return strings.NewReplacer(
		`\040`, " ",
		`\011`, "\t",
		`\012`, "\n",
		`\134`, `\`,
	).Replace(value)
}
