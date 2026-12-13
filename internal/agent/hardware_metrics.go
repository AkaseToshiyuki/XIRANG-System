package agent

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/xirang-grid/xirang/internal/domain"
)

func collectHardwareMetrics(hwmonRoot, drmRoot string) (CPUTemperatureReading, float64, float64, bool, bool, []AcceleratorObservation) {
	cpuTemperature := collectCPUTemperature(hwmonRoot)
	accelerators := make([]AcceleratorObservation, 0)
	seenPCI := map[string]bool{}
	for _, gpu := range detectNVIDIAGPUs(true) {
		accelerators = append(accelerators, AcceleratorObservation{
			ID: gpu.UUID, Vendor: "nvidia", UtilizationPercent: boundedPercent(gpu.Utilization),
			TemperatureC: gpu.Temperature, MemoryUsedBytes: gpu.MemoryUsedBytes, MemoryTotalBytes: gpu.MemoryTotalBytes,
			UtilizationAvailable: gpu.UtilizationAvailable, TemperatureAvailable: gpu.TemperatureAvailable,
		})
		seenPCI[gpu.PCIAddress] = true
	}
	entries, _ := os.ReadDir(drmRoot)
	var cardPaths []string
	for _, prefix := range []string{"card", "renderD"} {
		for _, entry := range entries {
			index, ok := strings.CutPrefix(entry.Name(), prefix)
			if !ok {
				continue
			}
			if _, err := strconv.ParseUint(index, 10, 16); err == nil {
				cardPaths = append(cardPaths, filepath.Join(drmRoot, entry.Name(), "device"))
			}
		}
	}
	for _, devicePath := range cardPaths {
		resolved, err := filepath.EvalSymlinks(devicePath)
		if err != nil {
			continue
		}
		pciAddress := normalizePCIAddress(filepath.Base(resolved))
		if seenPCI[pciAddress] {
			continue
		}
		vendorID := strings.TrimSpace(readText(filepath.Join(devicePath, "vendor")))
		vendor := drmGPUVendor(devicePath, vendorID)
		if vendor == "" {
			continue
		}
		utilizationText := strings.TrimSpace(readText(filepath.Join(devicePath, "gpu_busy_percent")))
		utilization, utilizationErr := strconv.ParseFloat(utilizationText, 64)
		available := utilizationErr == nil && utilization >= 0 && utilization <= 100
		if !available {
			utilization = 0
		}
		seenPCI[pciAddress] = true
		var used, total uint64
		if vendor == "amd" {
			used, _ = strconv.ParseUint(strings.TrimSpace(readText(filepath.Join(devicePath, "mem_info_vram_used"))), 10, 64)
			total, _ = strconv.ParseUint(strings.TrimSpace(readText(filepath.Join(devicePath, "mem_info_vram_total"))), 10, 64)
		}
		temperature := collectDeviceTemperature(filepath.Join(devicePath, "hwmon"))
		accelerators = append(accelerators, AcceleratorObservation{
			ID: pciAddress, Vendor: vendor, MemoryUsedBytes: used, MemoryTotalBytes: total, UtilizationPercent: boundedPercent(utilization), TemperatureC: temperature,
			UtilizationAvailable: available, TemperatureAvailable: temperature > 0,
		})
	}
	var maximumTemperature, utilizationSum float64
	var utilizationCount int
	var temperatureAvailable bool
	for _, metric := range accelerators {
		if metric.TemperatureAvailable && metric.TemperatureC > maximumTemperature {
			maximumTemperature = metric.TemperatureC
			temperatureAvailable = true
		}
		if metric.UtilizationAvailable {
			utilizationSum += metric.UtilizationPercent
			utilizationCount++
		}
	}
	averageUtilization := float64(0)
	if utilizationCount > 0 {
		averageUtilization = utilizationSum / float64(utilizationCount)
	}
	return cpuTemperature, maximumTemperature, averageUtilization, utilizationCount > 0, temperatureAvailable, accelerators
}

func collectCPUTemperature(root string) CPUTemperatureReading {
	result := CPUTemperatureReading{Source: "hwmon/thermal-zone", Confidence: "high"}
	entries, _ := os.ReadDir(root)
	for _, entry := range entries {
		directory := filepath.Join(root, entry.Name())
		name := strings.ToLower(strings.TrimSpace(readText(filepath.Join(directory, "name"))))
		isCPU := strings.Contains(name, "coretemp") || strings.Contains(name, "k10temp") || strings.Contains(name, "cpu") || strings.Contains(name, "soc") || strings.Contains(name, "acpitz")
		deviceID := entry.Name()
		if device, err := filepath.EvalSymlinks(filepath.Join(directory, "device")); err == nil {
			deviceID = name + "/" + filepath.Base(device)
		}
		inputs, _ := filepath.Glob(filepath.Join(directory, "temp*_input"))
		for _, input := range inputs {
			channel := strings.TrimSuffix(filepath.Base(input), "_input")
			label := strings.TrimSpace(readText(filepath.Join(directory, channel+"_label")))
			if name == "k10temp" && label == "" {
				switch channel {
				case "temp1":
					label = "Tctl"
				case "temp2":
					label = "Tdie"
				}
			}
			if !isCPU && !cpuHwmonLabel(strings.ToLower(label)) {
				continue
			}
			id := strings.TrimSpace(deviceID + "/" + channel + " " + label)
			result.addSensor(id, readTemperature(input))
		}
	}
	// Keep the raw fan-control channel available for diagnostics.
	obs := domain.NodeResourceObservation{CPUSensorTemperatures: result.Sensors}
	if _, ok := obs.SeparateCPUControl(); ok {
		result.Celsius = obs.CPUTemperatureC
		if !obs.CPUTemperatureAvailable {
			result.Source, result.Confidence = obs.CPUTemperatureSource, obs.CPUTemperatureConfidence
		}
	}
	if result.Celsius == 0 && root == "/sys/class/hwmon" {
		zones, _ := filepath.Glob("/sys/class/thermal/thermal_zone*")
		for _, zone := range zones {
			kind := strings.ToLower(strings.TrimSpace(readText(filepath.Join(zone, "type"))))
			if strings.Contains(kind, "cpu") || strings.Contains(kind, "soc") || strings.Contains(kind, "package") || strings.Contains(kind, "x86_pkg") || strings.Contains(kind, "acpitz") {
				if c := readTemperature(filepath.Join(zone, "temp")); validTemperature(c) {
					result.addSensor(filepath.Base(zone)+"/"+kind, c)
					result.Source, result.Confidence = "hwmon/thermal-zone", "high"
				}
			}
		}
	}
	return result
}

func cpuHwmonLabel(label string) bool {
	for _, excluded := range []string{"gpu", "nvme", "wifi", "ambient"} {
		if strings.Contains(label, excluded) {
			return false
		}
	}
	for _, cpu := range []string{"cpu", "soc", "package", "tdie", "tctl", "core"} {
		if strings.Contains(label, cpu) {
			return true
		}
	}
	return false
}

func collectDeviceTemperature(root string) float64 {
	paths, _ := filepath.Glob(filepath.Join(root, "hwmon*", "temp*_input"))
	legacy, _ := filepath.Glob(filepath.Join(root, "temp*_input"))
	paths = append(paths, legacy...)
	var maximum float64
	for _, path := range paths {
		if value := readTemperature(path); value > maximum {
			maximum = value
		}
	}
	return maximum
}

func readTemperature(path string) float64 {
	value, err := strconv.ParseFloat(strings.TrimSpace(readText(path)), 64)
	if err != nil {
		return 0
	}
	if value > 1000 {
		value /= 1000
	}
	if value <= 0 || value >= 250 {
		return 0
	}
	return value
}

func boundedPercent(value float64) float64 {
	if value < 0 {
		return 0
	}
	if value > 100 {
		return 100
	}
	return value
}
