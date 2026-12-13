package main

import (
	"bytes"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/config"
)

// testMemory is the memory every node in this package's tests sees, so a RAM
// warning is decided by the document and not by the machine running the test.
const testMemory = 1 << 30

func TestMain(m *testing.M) {
	visibleMemory = func() int64 { return testMemory }
	os.Exit(m.Run())
}

// ramOnlyChannels is a RAM-only node with two channels, each projecting 600 MB:
// 20 Mbit/s over a 240 s window.
const ramOnlyChannels = `
channels: {
	a: {
		window: "240s"
		inputs: hi: {
			address: {transport: "udp", host: "239.0.0.1", port: 5000}
			tracks: [{name: "v1", kind: "video", bandwidth: 20_000_000, pid: 256}]
		}
	}
	b: {
		window: "240s"
		inputs: hi: {
			address: {transport: "udp", host: "239.0.0.2", port: 5000}
			tracks: [{name: "v1", kind: "video", bandwidth: 20_000_000, pid: 256}]
		}
	}
}
`

// A RAM-only node's windows all land in one process's RAM, so the warning sums
// them and compares the sum with the memory the process can see, and names
// every channel that contributes (#2677 row 13). Two 600 MB windows are under
// any one-channel threshold and over 1 GiB together; with 2 GiB visible, the
// same two fit and nothing is said.
func TestTheRAMWarningSumsEveryRAMOnlyWindowAgainstTheVisibleMemory(t *testing.T) {
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(ramOnlyChannels)))
	if err != nil {
		t.Fatalf("loading the two channels: %v", err)
	}
	if cfg.Node.Spills() {
		t.Fatal("the document opens a spill tier; the RAM warning is a RAM-only node's")
	}
	for _, each := range []struct {
		memory int64
		want   []string
	}{
		{1 << 30, []string{"channels.a.window", "channels.b.window"}},
		{2 << 30, nil},
		// A memory this build cannot read judges nothing.
		{0, nil},
	} {
		var log bytes.Buffer
		findings := warnIfTheRAMCannotHoldTheWindows(slog.New(slog.NewTextHandler(&log, nil)), cfg, each.memory)
		var got []string
		for _, finding := range findings {
			got = append(got, finding.Path)
		}
		if strings.Join(got, " ") != strings.Join(each.want, " ") {
			t.Errorf("1.2 GB of windows against %d MiB visible: findings on %v, want %v",
				each.memory>>20, got, each.want)
		}
		if warned := strings.Count(log.String(), "has to fit in RAM"); warned != len(each.want) {
			t.Errorf("against %d MiB visible: %d WARN lines, want %d:\n%s", each.memory>>20, warned, len(each.want), &log)
		}
	}
}

// The memory a process in a cgroup can see is the smallest memory.max on its
// path up to the root, and "max" sets none.
func TestTheCgroupLimitIsTheSmallestMemoryMaxOnTheProcesssPath(t *testing.T) {
	for _, each := range []struct {
		name  string
		files map[string]string
		want  int64
	}{
		{"no cgroup v2", map[string]string{}, 0},
		{"a container's own namespace", map[string]string{
			"/proc/self/cgroup":         "0::/\n",
			"/sys/fs/cgroup/memory.max": "536870912\n",
		}, 512 << 20},
		{"a parent's limit bounds its child", map[string]string{
			"/proc/self/cgroup": "0::/system.slice/open-origin.service\n",
			"/sys/fs/cgroup/system.slice/open-origin.service/memory.max": "max\n",
			"/sys/fs/cgroup/system.slice/memory.max":                     "2147483648\n",
		}, 2 << 30},
		{"the child's is the smaller", map[string]string{
			"/proc/self/cgroup": "12:memory:/x\n0::/system.slice/open-origin.service\n",
			"/sys/fs/cgroup/system.slice/open-origin.service/memory.max": "1073741824\n",
			"/sys/fs/cgroup/system.slice/memory.max":                     "2147483648\n",
		}, 1 << 30},
		{"unlimited", map[string]string{
			"/proc/self/cgroup":         "0::/\n",
			"/sys/fs/cgroup/memory.max": "max\n",
		}, 0},
	} {
		read := func(name string) ([]byte, error) {
			if content, ok := each.files[name]; ok {
				return []byte(content), nil
			}
			return nil, errors.Join(fs.ErrNotExist, errors.New(name))
		}
		if got := cgroupMemoryLimit(read); got != each.want {
			t.Errorf("%s: %d bytes, want %d", each.name, got, each.want)
		}
	}
}

// The memory a process can see is the smaller of the machine's and its
// cgroup's, where a zero is one that was not read and loses to any that was.
func TestTheVisibleMemoryIsTheSmallerOfPhysicalAndTheCgroupLimit(t *testing.T) {
	for _, each := range []struct{ physical, limit, want int64 }{
		{16 << 30, 1 << 30, 1 << 30},
		{1 << 30, 2 << 30, 1 << 30},
		{8 << 30, 0, 8 << 30},
		{0, 2 << 30, 2 << 30},
		{0, 0, 0},
	} {
		if got := smallerKnown(each.physical, each.limit); got != each.want {
			t.Errorf("physical %d MiB, cgroup %d MiB: %d MiB, want %d MiB",
				each.physical>>20, each.limit>>20, got>>20, each.want>>20)
		}
	}
}
