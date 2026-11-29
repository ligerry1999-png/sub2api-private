package sysutil

import (
	"math"
	"os"
	"path"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"

	"github.com/shirou/gopsutil/v4/mem"
)

const cgroupRoot = "/sys/fs/cgroup"
const noCgroupMemoryLimit = uint64(math.MaxUint64)

type cgroupMemoryBound struct {
	limit      uint64
	unresolved bool
}

// MemoryLimitBytes returns the memory available to this process: the smallest
// of physical memory, the cgroup (container/systemd) limit and GOMEMLIMIT.
// It returns 0 for an explicit zero limit or an unresolved process hierarchy
// without GOMEMLIMIT. A visible ancestor may only bound the unknown limit.
func MemoryLimitBytes() uint64 {
	goLimit := debug.SetMemoryLimit(-1)
	if goLimit == 0 {
		return 0
	}
	var physical uint64
	if vm, err := mem.VirtualMemory(); err == nil {
		physical = vm.Total
	}
	return memoryLimitFromSources(physical, goMemoryLimit(goLimit), cgroupMemoryLimit(cgroupRoot, "/proc/self/cgroup"))
}

func memoryLimitFromSources(physical, goLimit uint64, cgroup cgroupMemoryBound) uint64 {
	if cgroup.unresolved && goLimit == 0 {
		return 0
	}
	limit := minPositive(physical, goLimit)
	if cgroup.limit == noCgroupMemoryLimit {
		return limit
	}
	if limit == 0 {
		return cgroup.limit
	}
	return min(limit, cgroup.limit)
}

// cgroupMemoryLimit returns the tightest memory limit on this process's cgroup
// path and whether an inherited mount left a part of the path unknown.
// A visible ancestor still provides a hard upper bound in that case.
func cgroupMemoryLimit(root, selfCgroupFile string) cgroupMemoryBound {
	unified, memory := cgroupMemoryMounts(filepath.Join(filepath.Dir(selfCgroupFile), "mountinfo"), root)
	var unifiedPath, memoryPath string
	if raw, err := os.ReadFile(selfCgroupFile); err == nil {
		// Each line is "hierarchy-ID:controller-list:cgroup-path".
		for _, line := range strings.Split(string(raw), "\n") {
			fields := strings.SplitN(line, ":", 3)
			if len(fields) != 3 {
				continue
			}
			switch {
			case fields[1] == "":
				unifiedPath = fields[2]
			case slices.Contains(strings.Split(fields[1], ","), "memory"):
				memoryPath = fields[2]
			}
		}
	}
	// A controller attached to a v1 hierarchy is unavailable in v2, even
	// when the same process also belongs to the unified hierarchy.
	if memoryPath != "" {
		return memoryLimitAtMounts(memory, memoryPath, "memory.limit_in_bytes")
	}
	if unifiedPath != "" {
		return memoryLimitAtMounts(unified, unifiedPath, "memory.max")
	}
	// If membership could not be read, check the conventional mount roots.
	v2 := memoryLimitAtMounts(unified, unifiedPath, "memory.max")
	v1 := memoryLimitAtMounts(memory, memoryPath, "memory.limit_in_bytes")
	return cgroupMemoryBound{limit: min(v2.limit, v1.limit), unresolved: v2.unresolved || v1.unresolved}
}

type cgroupMemoryMount struct {
	point string
	root  string
}

// Mountinfo gives the hierarchy root exposed at each cgroup mount point.
func cgroupMemoryMounts(mountInfoFile, defaultRoot string) (unified, memory []cgroupMemoryMount) {
	raw, _ := os.ReadFile(mountInfoFile)
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	for _, line := range strings.Split(string(raw), "\n") {
		mount, fs, ok := strings.Cut(line, " - ")
		if !ok || (!strings.HasPrefix(fs, "cgroup ") && !strings.HasPrefix(fs, "cgroup2 ")) {
			continue
		}
		fields := strings.Fields(mount)
		if len(fields) < 5 {
			continue
		}
		fsFields := strings.Fields(fs)
		if len(fsFields) < 3 {
			continue
		}
		point := cgroupMemoryMount{point: unescape.Replace(fields[4]), root: unescape.Replace(fields[3])}
		switch {
		case fsFields[0] == "cgroup2":
			unified = append(unified, point)
		case fsFields[0] == "cgroup" && slices.Contains(strings.Split(fsFields[2], ","), "memory"):
			memory = append(memory, point)
		}
	}
	if len(unified) == 0 {
		unified = append(unified, cgroupMemoryMount{point: defaultRoot, root: "/"})
	}
	if len(memory) == 0 {
		memory = append(memory, cgroupMemoryMount{point: filepath.Join(defaultRoot, "memory"), root: "/"})
	}
	return unified, memory
}

func memoryLimitAtMounts(mounts []cgroupMemoryMount, groupPath, limitFile string) cgroupMemoryBound {
	limit := noCgroupMemoryLimit
	membershipKnown := groupPath != ""
	if !membershipKnown {
		groupPath = "/"
	}
	resolved := false
	partial := false
	inheritedAncestor := false
	for _, mount := range mounts {
		root := strings.TrimSuffix(mount.root, "/")
		relative, ok := strings.CutPrefix(groupPath, root+"/")
		if groupPath == root {
			relative, ok = "", true
		}
		if ok {
			mountLimit, readable := cgroupPathMemoryLimit(mount.point, relative, limitFile)
			// A v2 subtree mount exposes the process but can hide stricter
			// ancestor limits above its mount root.
			if root != "" && limitFile == "memory.max" {
				partial = true
			} else {
				resolved = resolved || readable
			}
			limit = min(limit, mountLimit)
		} else if root != "" && strings.ReplaceAll(root, "/..", "") == "" {
			// A mount inherited across a cgroup namespace boundary can expose
			// an ancestor root as /.. without exposing the namespace root's name.
			partial = true
			inheritedAncestor = true
			mountLimit, _ := cgroupPathMemoryLimit(mount.point, "", limitFile)
			limit = min(limit, mountLimit)
		}
	}
	// A locally mounted v2 "/" may be only the namespace root. Seeing an
	// inherited ancestor proves that mount does not cover the whole path.
	unresolved := !resolved && (partial || membershipKnown) || inheritedAncestor && limitFile == "memory.max"
	return cgroupMemoryBound{limit: limit, unresolved: unresolved}
}

// cgroupPathMemoryLimit walks from the cgroup up to the mount root. Levels not
// visible in this mount (e.g. a host path inside a container) are skipped.
// Reads go through os.Root, so a cgroup path from /proc/self/cgroup can never
// resolve outside the mount.
func cgroupPathMemoryLimit(mount, cgroupPath, limitFile string) (uint64, bool) {
	mountRoot, err := os.OpenRoot(mount)
	if err != nil {
		return noCgroupMemoryLimit, false
	}
	defer func() { _ = mountRoot.Close() }()
	limit := noCgroupMemoryLimit
	dir := path.Clean("/" + cgroupPath)
	measured, readFailed := false, false
	if limitFile == "memory.limit_in_bytes" {
		// The v1 controller reports inherited limits even for ancestors outside
		// the visible subtree mount.
		statFile := filepath.Join(filepath.FromSlash(strings.TrimPrefix(dir, "/")), "memory.stat")
		if raw, err := mountRoot.ReadFile(statFile); err == nil {
			for _, line := range strings.Split(string(raw), "\n") {
				if field, value, ok := strings.Cut(line, " "); ok && field == "hierarchical_memory_limit" {
					limit, measured = parseCgroupLimit(value)
					break
				}
			}
		}
	}
	for ; ; dir = path.Dir(dir) {
		name := filepath.Join(filepath.FromSlash(strings.TrimPrefix(dir, "/")), limitFile)
		raw, err := mountRoot.ReadFile(name)
		if err == nil {
			memoryLimit, valid := parseCgroupLimit(string(raw))
			limit = min(limit, memoryLimit)
			measured = measured || valid
			readFailed = readFailed || !valid
		} else if !os.IsNotExist(err) {
			readFailed = true
		}
		if dir == "/" {
			return limit, measured && !readFailed
		}
	}
}

func parseCgroupLimit(text string) (uint64, bool) {
	text = strings.TrimSpace(text)
	if text == "max" {
		return noCgroupMemoryLimit, true
	}
	v, err := strconv.ParseUint(text, 10, 64)
	// v2 reports "max" when unlimited; v1 reports a page-rounded huge value.
	if err != nil || v >= 1<<60 {
		return noCgroupMemoryLimit, err == nil
	}
	return v, true
}

func goMemoryLimit(limit int64) uint64 {
	if limit <= 0 || limit == math.MaxInt64 {
		return 0
	}
	return uint64(limit)
}

func minPositive(values ...uint64) uint64 {
	var out uint64
	for _, v := range values {
		if v > 0 && (out == 0 || v < out) {
			out = v
		}
	}
	return out
}
