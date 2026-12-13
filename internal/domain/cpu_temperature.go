package domain

import "strings"

// IsCPUControlSensor identifies the k10temp cooling-control channel. The older
// kernel ABI can omit its label; temp1 of a known k10temp device is Tctl.
func IsCPUControlSensor(id string) bool {
	name := strings.ToLower(strings.TrimSpace(id))
	return name == "tctl" || strings.HasSuffix(name, " tctl") || (strings.Contains(name, "k10temp/") && strings.HasSuffix(name, "/temp1"))
}

// SeparateCPUControl keeps the raw control value while correcting older Agent
// summaries that took the maximum across both physical and control channels.
func (s *NodeResourceObservation) SeparateCPUControl() (control float64, present bool) {
	var physical float64
	hasPhysical := false
	for id, value := range s.CPUSensorTemperatures {
		if IsCPUControlSensor(id) {
			if !present || value > control {
				control = value
			}
			present = true
		} else {
			if !hasPhysical || value > physical {
				physical = value
			}
			hasPhysical = true
		}
	}
	if present {
		s.CPUTemperatureC, s.CPUTemperatureAvailable = physical, hasPhysical
		if !hasPhysical {
			s.CPUTemperatureSource = "hwmon/k10temp/Tctl"
			s.CPUTemperatureConfidence = "low"
		}
	}
	return control, present
}
