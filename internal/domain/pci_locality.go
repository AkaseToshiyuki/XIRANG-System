package domain

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// PCIPath starts at the Linux PCI root bus and ends at the last upstream
// bridge. Excluding the endpoint makes common prefixes comparable across GPUs.
type PCIAffinity struct {
	PCIPath   string `json:"pciPath,omitempty"`
	LocalCPUs string `json:"localCpus,omitempty"`
}

var pciBus = regexp.MustCompile(`^pci[0-9a-f]{4,8}:[0-9a-f]{2}$`)
var pciFunction = regexp.MustCompile(`^[0-9a-f]{4,8}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$`)

// CanonicalPCIAddress joins PCI identities from drivers and sysfs using
// the numeric segment, including nonzero segments and zero-padded NVIDIA IDs.
func CanonicalPCIAddress(address string) (string, bool) {
	address = strings.ToLower(strings.TrimSpace(address))
	if strings.Count(address, ":") == 1 {
		address = "0000:" + address
	}
	if !pciFunction.MatchString(address) {
		return "", false
	}
	segment, rest, _ := strings.Cut(address, ":")
	n, _ := strconv.ParseUint(segment, 16, 32)
	return fmt.Sprintf("%04x:%s", n, rest), true
}

func (a PCIAffinity) Valid() bool {
	if len(a.PCIPath) > 512 || len(a.LocalCPUs) > 16384 {
		return false
	}
	if a.PCIPath != "" {
		hops := strings.Split(a.PCIPath, "/")
		if !pciBus.MatchString(hops[0]) {
			return false
		}
		for _, bridge := range hops[1:] {
			if !pciFunction.MatchString(bridge) {
				return false
			}
		}
	}
	cpus, err := ParseCPUSet(a.LocalCPUs)
	return err == nil && len(cpus) <= 4096
}
