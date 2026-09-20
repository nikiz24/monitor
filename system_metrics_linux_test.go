package monitor

import (
	"os"
	"testing"
)

func TestReadProcessCPULimitCoresUsesResolvedCgroupV2Quota(t *testing.T) {
	readFile := mapSystemReadFile(map[string]string{
		"/proc/self/cgroup":                        "0::/kubepods/pod-a/container-b\n",
		"/proc/self/mountinfo":                     "29 23 0:26 /kubepods /sys/fs/cgroup rw,nosuid,nodev,noexec,relatime - cgroup2 cgroup rw\n",
		"/sys/fs/cgroup/pod-a/container-b/cpu.max": "150000 100000\n",
		"/sys/fs/cgroup/cpu/cpu.cfs_quota_us":      "400000\n",
		"/sys/fs/cgroup/cpu/cpu.cfs_period_us":     "100000\n",
	})

	if got := readProcessCPULimitCores(readFile, 8); got != 1.5 {
		t.Fatalf("CPU limit = %v, want 1.5", got)
	}
}

func TestReadProcessCPULimitCoresUsesResolvedCgroupV1Quota(t *testing.T) {
	readFile := mapSystemReadFile(map[string]string{
		"/proc/self/cgroup":                                "5:cpu,cpuacct:/docker/container-a\n",
		"/proc/self/mountinfo":                             "30 23 0:27 /docker /sys/fs/cgroup/cpu rw,relatime - cgroup cgroup rw,cpu,cpuacct\n",
		"/sys/fs/cgroup/cpu/container-a/cpu.cfs_quota_us":  "250000\n",
		"/sys/fs/cgroup/cpu/container-a/cpu.cfs_period_us": "100000\n",
	})

	if got := readProcessCPULimitCores(readFile, 8); got != 2.5 {
		t.Fatalf("CPU limit = %v, want 2.5", got)
	}
}

func TestReadProcessCPULimitCoresFallsBackForUnlimitedV2(t *testing.T) {
	readFile := mapSystemReadFile(map[string]string{
		"/proc/self/cgroup":                    "0::/service\n",
		"/proc/self/mountinfo":                 "29 23 0:26 / /sys/fs/cgroup rw,relatime - cgroup2 cgroup rw\n",
		"/sys/fs/cgroup/service/cpu.max":       "max 100000\n",
		"/sys/fs/cgroup/cpu/cpu.cfs_quota_us":  "100000\n",
		"/sys/fs/cgroup/cpu/cpu.cfs_period_us": "100000\n",
	})

	if got := readProcessCPULimitCores(readFile, 6); got != 6 {
		t.Fatalf("CPU limit = %v, want GOMAXPROCS fallback 6", got)
	}
}

func TestReadProcessCPULimitCoresFallsBackWhenQuotaFilesAreUnavailable(t *testing.T) {
	if got := readProcessCPULimitCores(mapSystemReadFile(nil), 3); got != 3 {
		t.Fatalf("CPU limit = %v, want GOMAXPROCS fallback 3", got)
	}
}

func TestCgroupQuotaParsersRejectInvalidValues(t *testing.T) {
	readFile := mapSystemReadFile(map[string]string{
		"/v2":     "100000 0\n",
		"/quota":  "not-a-number\n",
		"/period": "100000\n",
	})
	if result := readCgroupV2CPUQuota(readFile, "/v2"); result.found {
		t.Fatalf("invalid cgroup v2 quota was accepted: %#v", result)
	}
	if result := readCgroupV1CPUQuota(readFile, "/quota", "/period"); result.found {
		t.Fatalf("invalid cgroup v1 quota was accepted: %#v", result)
	}
}

func mapSystemReadFile(files map[string]string) systemReadFile {
	return func(name string) ([]byte, error) {
		value, exists := files[name]
		if !exists {
			return nil, os.ErrNotExist
		}
		return []byte(value), nil
	}
}
