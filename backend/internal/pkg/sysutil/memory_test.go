package sysutil

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func writeFile(t *testing.T, file, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
	require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
}

func TestCgroupMemoryLimit(t *testing.T) {
	t.Run("v2 namespaced root", func(t *testing.T) {
		root := t.TempDir()
		self := filepath.Join(t.TempDir(), "cgroup")
		writeFile(t, self, "0::/\n")
		writeFile(t, filepath.Join(root, "memory.max"), "4294967296\n")
		require.Equal(t, uint64(4<<30), cgroupMemoryLimit(root, self).limit)
	})

	t.Run("v2 tightest limit along the path", func(t *testing.T) {
		root := t.TempDir()
		self := filepath.Join(t.TempDir(), "cgroup")
		writeFile(t, self, "0::/system.slice/sub2api.service\n")
		writeFile(t, filepath.Join(root, "memory.max"), "max\n")
		writeFile(t, filepath.Join(root, "system.slice", "memory.max"), "8589934592\n")
		writeFile(t, filepath.Join(root, "system.slice", "sub2api.service", "memory.max"), "max\n")
		require.Equal(t, uint64(8<<30), cgroupMemoryLimit(root, self).limit)
	})

	t.Run("v2 subtree mount", func(t *testing.T) {
		root := t.TempDir()
		proc := t.TempDir()
		self := filepath.Join(proc, "cgroup")
		writeFile(t, self, "0::/tenant/relay\n")
		writeFile(t, filepath.Join(proc, "mountinfo"), "42 31 0:29 /tenant "+root+" rw - cgroup2 cgroup rw\n")
		writeFile(t, filepath.Join(root, "memory.max"), "max\n")
		writeFile(t, filepath.Join(root, "relay", "memory.max"), "8589934592\n")
		require.Equal(t, uint64(8<<30), cgroupMemoryLimit(root, self).limit)
	})

	t.Run("v2 preserves spaces in group path", func(t *testing.T) {
		root := t.TempDir()
		proc := t.TempDir()
		self := filepath.Join(proc, "cgroup")
		writeFile(t, self, "0::/tenant/relay \n")
		writeFile(t, filepath.Join(proc, "mountinfo"), "42 31 0:29 /tenant "+root+" rw - cgroup2 cgroup rw\n")
		writeFile(t, filepath.Join(root, "memory.max"), "4294967296\n")
		writeFile(t, filepath.Join(root, "relay ", "memory.max"), "536870912\n")
		require.Equal(t, uint64(512<<20), cgroupMemoryLimit(root, self).limit)
	})

	t.Run("v2 unlimited", func(t *testing.T) {
		root := t.TempDir()
		self := filepath.Join(t.TempDir(), "cgroup")
		writeFile(t, self, "0::/\n")
		writeFile(t, filepath.Join(root, "memory.max"), "max\n")
		require.Equal(t, noCgroupMemoryLimit, cgroupMemoryLimit(root, self).limit)
	})

	t.Run("v2 zero child limit", func(t *testing.T) {
		root := t.TempDir()
		self := filepath.Join(t.TempDir(), "cgroup")
		writeFile(t, self, "0::/child\n")
		writeFile(t, filepath.Join(root, "memory.max"), "1073741824\n")
		writeFile(t, filepath.Join(root, "child", "memory.max"), "0\n")
		require.Zero(t, cgroupMemoryLimit(root, self).limit)
	})

	t.Run("v1 limit and unlimited sentinel", func(t *testing.T) {
		root := t.TempDir()
		self := filepath.Join(t.TempDir(), "missing")
		writeFile(t, filepath.Join(root, "memory", "memory.limit_in_bytes"), "2147483648\n")
		require.Equal(t, uint64(2<<30), cgroupMemoryLimit(root, self).limit)

		writeFile(t, filepath.Join(root, "memory", "memory.limit_in_bytes"), "9223372036854771712\n")
		require.Equal(t, noCgroupMemoryLimit, cgroupMemoryLimit(root, self).limit)
	})

	t.Run("v1 tightest limit along the memory controller path", func(t *testing.T) {
		root := t.TempDir()
		self := filepath.Join(t.TempDir(), "cgroup")
		writeFile(t, self, "12:pids:/system.slice/sub2api.service\n9:memory:/system.slice/sub2api.service\n1:name=systemd:/system.slice/sub2api.service\n0::/system.slice/sub2api.service\n")
		writeFile(t, filepath.Join(root, "memory", "memory.limit_in_bytes"), "9223372036854771712\n")
		writeFile(t, filepath.Join(root, "memory", "system.slice", "memory.limit_in_bytes"), "9223372036854771712\n")
		writeFile(t, filepath.Join(root, "memory", "system.slice", "sub2api.service", "memory.limit_in_bytes"), "4294967296\n")
		bound := cgroupMemoryLimit(root, self)
		require.Equal(t, cgroupMemoryBound{limit: 4 << 30}, bound)
		require.Equal(t, uint64(4<<30), memoryLimitFromSources(16<<30, 0, bound))
	})

	t.Run("v1 combined controller list", func(t *testing.T) {
		root := t.TempDir()
		self := filepath.Join(t.TempDir(), "cgroup")
		writeFile(t, self, "5:cpuset,memory:/app\n")
		writeFile(t, filepath.Join(root, "memory", "app", "memory.limit_in_bytes"), "3221225472\n")
		require.Equal(t, uint64(3<<30), cgroupMemoryLimit(root, self).limit)
	})

	t.Run("v1 combined controller mount", func(t *testing.T) {
		root := t.TempDir()
		proc := t.TempDir()
		self := filepath.Join(proc, "cgroup")
		memoryMount := filepath.Join(root, "memory,cpuset")
		writeFile(t, self, "5:memory,cpuset:/tenant/relay\n")
		writeFile(t, filepath.Join(proc, "mountinfo"), "42 31 0:29 /tenant "+memoryMount+" rw - cgroup cgroup rw,memory,cpuset\n")
		writeFile(t, filepath.Join(memoryMount, "relay", "memory.limit_in_bytes"), "2147483648\n")
		require.Equal(t, uint64(2<<30), cgroupMemoryLimit(root, self).limit)
	})

	t.Run("v1 inherits a tighter limit outside the mounted subtree", func(t *testing.T) {
		root := t.TempDir()
		proc := t.TempDir()
		self := filepath.Join(proc, "cgroup")
		writeFile(t, self, "5:memory:/tenant/relay\n")
		writeFile(t, filepath.Join(proc, "mountinfo"), "42 31 0:29 /tenant/relay "+root+" rw - cgroup cgroup rw,memory\n")
		writeFile(t, filepath.Join(root, "memory.limit_in_bytes"), "9223372036854771712\n")
		writeFile(t, filepath.Join(root, "memory.stat"), "rss 4096\nhierarchical_memory_limit 268435456\n")
		require.Equal(t, uint64(256<<20), cgroupMemoryLimit(root, self).limit)
	})

	t.Run("v2 custom unified mount", func(t *testing.T) {
		root := t.TempDir()
		proc := t.TempDir()
		self := filepath.Join(proc, "cgroup")
		customMount := filepath.Join(t.TempDir(), "unified")
		writeFile(t, self, "0::/tenant/relay\n")
		writeFile(t, filepath.Join(proc, "mountinfo"),
			"41 31 0:29 /other "+root+" rw - cgroup2 cgroup rw\n"+
				"42 31 0:29 /tenant "+customMount+" rw - cgroup2 cgroup rw\n")
		writeFile(t, filepath.Join(root, "memory.max"), "67108864\n")
		writeFile(t, filepath.Join(customMount, "relay", "memory.max"), "536870912\n")
		require.Equal(t, uint64(512<<20), cgroupMemoryLimit(root, self).limit)
	})

	t.Run("v2 subtree without visible ancestors does not infer a host budget", func(t *testing.T) {
		root := t.TempDir()
		proc := t.TempDir()
		self := filepath.Join(proc, "cgroup")
		hostMount := filepath.Join(t.TempDir(), "unified")
		writeFile(t, self, "0::/hosting/tenant/relay\n")
		subtree := "41 31 0:29 /hosting/tenant " + root + " rw - cgroup2 cgroup rw\n"
		writeFile(t, filepath.Join(proc, "mountinfo"), subtree)
		writeFile(t, filepath.Join(root, "memory.max"), "max\n")
		writeFile(t, filepath.Join(root, "relay", "memory.max"), "max\n")

		partial := cgroupMemoryLimit(root, self)
		require.Equal(t, cgroupMemoryBound{limit: noCgroupMemoryLimit, unresolved: true}, partial)
		require.Zero(t, memoryLimitFromSources(16<<30, 0, partial))

		writeFile(t, filepath.Join(proc, "mountinfo"), subtree+"42 31 0:29 / "+hostMount+" rw - cgroup2 cgroup rw\n")
		writeFile(t, filepath.Join(hostMount, "hosting", "tenant", "relay", "memory.max"), "max\n")
		writeFile(t, filepath.Join(hostMount, "hosting", "memory.max"), "536870912\n")
		bound := cgroupMemoryLimit(root, self)
		require.Equal(t, cgroupMemoryBound{limit: 512 << 20}, bound)
		require.Equal(t, uint64(512<<20), memoryLimitFromSources(16<<30, 0, bound))
	})

	t.Run("unrelated mount leaves the process cgroup unresolved", func(t *testing.T) {
		root := t.TempDir()
		proc := t.TempDir()
		self := filepath.Join(proc, "cgroup")
		writeFile(t, self, "0::/tenant/relay\n")
		writeFile(t, filepath.Join(proc, "mountinfo"), "41 31 0:29 /other "+root+" rw - cgroup2 cgroup rw\n")
		writeFile(t, filepath.Join(root, "memory.max"), "67108864\n")
		bound := cgroupMemoryLimit(root, self)
		require.Equal(t, cgroupMemoryBound{limit: noCgroupMemoryLimit, unresolved: true}, bound)
		require.Zero(t, memoryLimitFromSources(16<<30, 0, bound))
		require.Equal(t, uint64(512<<20), memoryLimitFromSources(16<<30, 512<<20, bound))
	})

	t.Run("matching mount without readable limit data is unresolved", func(t *testing.T) {
		proc := t.TempDir()
		self := filepath.Join(proc, "cgroup")
		root := filepath.Join(t.TempDir(), "mount")
		writeFile(t, self, "0::/relay\n")
		writeFile(t, filepath.Join(proc, "mountinfo"), "42 31 0:29 / "+root+" rw - cgroup2 cgroup rw\n")
		unknown := cgroupMemoryBound{limit: noCgroupMemoryLimit, unresolved: true}
		require.Equal(t, unknown, cgroupMemoryLimit(root, self))
		require.NoError(t, os.MkdirAll(filepath.Join(root, "relay", "memory.max"), 0o755))
		writeFile(t, filepath.Join(root, "memory.max"), "max\n")
		// The root read succeeds but cannot stand in for an unreadable leaf.
		require.Equal(t, unknown, cgroupMemoryLimit(root, self))
		require.Zero(t, memoryLimitFromSources(16<<30, 0, unknown))
		require.NoError(t, os.Remove(filepath.Join(root, "relay", "memory.max")))
		writeFile(t, filepath.Join(root, "relay", "memory.max"), "max\n")
		require.Equal(t, cgroupMemoryBound{limit: noCgroupMemoryLimit}, cgroupMemoryLimit(root, self))
	})

	t.Run("namespace can inherit an ancestor mount", func(t *testing.T) {
		root := t.TempDir()
		proc := t.TempDir()
		self := filepath.Join(proc, "cgroup")
		localMount := filepath.Join(t.TempDir(), "unified")
		writeFile(t, self, "0::/relay\n")
		inherited := "41 31 0:29 /.. " + root + " rw - cgroup2 cgroup rw\n"
		writeFile(t, filepath.Join(proc, "mountinfo"), inherited)
		writeFile(t, filepath.Join(root, "memory.max"), "8589934592\n")
		writeFile(t, filepath.Join(root, "namespace", "relay", "memory.max"), "536870912\n")
		unresolved := cgroupMemoryLimit(root, self)
		require.Equal(t, cgroupMemoryBound{limit: 8 << 30, unresolved: true}, unresolved)
		require.Zero(t, memoryLimitFromSources(16<<30, 0, unresolved))
		require.Equal(t, uint64(512<<20), memoryLimitFromSources(16<<30, 512<<20, unresolved))

		writeFile(t, filepath.Join(root, "memory.max"), "536870912\n")
		visibleBound := cgroupMemoryLimit(root, self)
		require.Equal(t, cgroupMemoryBound{limit: 512 << 20, unresolved: true}, visibleBound)
		require.Equal(t, uint64(512<<20), memoryLimitFromSources(16<<30, 4<<30, visibleBound))

		writeFile(t, filepath.Join(proc, "mountinfo"), inherited+"42 31 0:29 / "+localMount+" rw - cgroup2 cgroup rw\n")
		writeFile(t, filepath.Join(localMount, "relay", "memory.max"), "536870912\n")
		require.Equal(t, cgroupMemoryBound{limit: 512 << 20, unresolved: true}, cgroupMemoryLimit(root, self))

		writeFile(t, filepath.Join(root, "memory.max"), "max\n")
		writeFile(t, filepath.Join(localMount, "relay", "memory.max"), "max\n")
		writeFile(t, filepath.Join(localMount, "memory.max"), "max\n")
		noVisibleBound := cgroupMemoryLimit(root, self)
		require.Equal(t, cgroupMemoryBound{limit: noCgroupMemoryLimit, unresolved: true}, noVisibleBound)
		require.Zero(t, memoryLimitFromSources(16<<30, 0, noVisibleBound))
	})

	t.Run("host path not visible in container mount falls back to root", func(t *testing.T) {
		root := t.TempDir()
		self := filepath.Join(t.TempDir(), "cgroup")
		writeFile(t, self, "9:memory:/docker/abc\n")
		writeFile(t, filepath.Join(root, "memory", "memory.limit_in_bytes"), "2147483648\n")
		require.Equal(t, uint64(2<<30), cgroupMemoryLimit(root, self).limit)
	})

	t.Run("cgroup path cannot escape the mount", func(t *testing.T) {
		parent := t.TempDir()
		root := filepath.Join(parent, "cgroup")
		self := filepath.Join(t.TempDir(), "cgroup")
		writeFile(t, filepath.Join(parent, "outside", "memory.max"), "1073741824\n")
		writeFile(t, filepath.Join(root, "memory.max"), "max\n")

		writeFile(t, self, "0::/../outside\n")
		require.Equal(t, noCgroupMemoryLimit, cgroupMemoryLimit(root, self).limit)

		t.Run("symlink", func(t *testing.T) {
			err := os.Symlink(filepath.Join(parent, "outside"), filepath.Join(root, "link"))
			const errorPrivilegeNotHeld syscall.Errno = 1314 // Windows ERROR_PRIVILEGE_NOT_HELD
			if runtime.GOOS == "windows" && errors.Is(err, errorPrivilegeNotHeld) {
				t.Skipf("symlink privilege unavailable: %v", err)
			}
			require.NoError(t, err)
			writeFile(t, self, "0::/link\n")
			require.Equal(t, noCgroupMemoryLimit, cgroupMemoryLimit(root, self).limit)
		})
	})

	t.Run("unavailable", func(t *testing.T) {
		require.Equal(t, noCgroupMemoryLimit, cgroupMemoryLimit(t.TempDir(), filepath.Join(t.TempDir(), "missing")).limit)
	})
}

func TestGoMemoryLimit(t *testing.T) {
	require.Zero(t, goMemoryLimit(math.MaxInt64))
	require.Equal(t, uint64(1<<30), goMemoryLimit(1<<30))
}

func TestMemoryLimitBytesHonorsZeroGoLimit(t *testing.T) {
	previous := debug.SetMemoryLimit(0)
	limit := MemoryLimitBytes()
	debug.SetMemoryLimit(previous)
	require.Zero(t, limit)
}

func TestMinPositive(t *testing.T) {
	require.Zero(t, minPositive(0, 0))
	require.Equal(t, uint64(3), minPositive(0, 5, 3, 0))
}
