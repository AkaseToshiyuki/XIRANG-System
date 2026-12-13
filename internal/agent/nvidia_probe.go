package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Starting nvidia-smi can request driver loading, and a host with only the
// control node then emits a kernel error for every telemetry sample.
type nvidiaProbeGate struct {
	mu     sync.Mutex
	next   time.Time
	active bool
}

var hostNVIDIAProbe nvidiaProbeGate

func (g *nvidiaProbeGate) allow(root string, now time.Time) bool {
	if runtime.GOOS != "linux" {
		return true
	}
	// A newly loaded driver must immediately bypass a cached absence.
	if _, err := os.Stat(filepath.Join(root, "proc/driver/nvidia/gpus")); err == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if now.Before(g.next) {
		return g.active
	}
	g.next = now.Add(30 * time.Second)
	g.active = false
	// Also support device pass-through without a visible host procfs.
	if devices, err := os.ReadDir(filepath.Join(root, "dev")); err == nil {
		for _, d := range devices {
			if index, ok := strings.CutPrefix(d.Name(), "nvidia"); ok {
				if _, err := strconv.ParseUint(index, 10, 32); err == nil {
					g.active = true
					return true
				}
			}
		}
	}
	// A present card may require its first probe to load the driver. On systems
	// with incomplete sysfs, permit a periodic retry too. Never treat nvidiactl
	// alone as evidence that a compute device is present.
	pci := filepath.Join(root, "sys/bus/pci/devices")
	devices, err := os.ReadDir(pci)
	if err != nil {
		return true
	}
	for _, d := range devices {
		path := filepath.Join(pci, d.Name())
		vendor, err := os.ReadFile(filepath.Join(path, "vendor"))
		if err != nil {
			return true
		}
		if strings.TrimSpace(string(vendor)) != "0x10de" {
			continue
		}
		class, err := os.ReadFile(filepath.Join(path, "class"))
		if err != nil {
			return true
		}
		c := strings.TrimSpace(string(class))
		if strings.HasPrefix(c, "0x03") || strings.HasPrefix(c, "0x12") {
			return true
		}
	}
	return false
}

// Some working drivers expose neither numbered devices nor the NVIDIA proc
// tree in the agent namespace. A successful query keeps normal cadence.
func (g *nvidiaProbeGate) observed() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.active = true
}
