package fs

import (
	"fmt"
	"runtime"
	"strconv"
	"strings"
)

// ValidateMultiNIC checks Multi-NIC options and their conflicts with --bind.
func (ci *ConfigInfo) ValidateMultiNIC() error {
	if !ci.MultiNIC {
		if len(ci.MultiNICInterfaces) != 0 || len(ci.MultiNICWeights) != 0 || (ci.MultiNICPolicy != "" && ci.MultiNICPolicy != "round-robin") {
			return fmt.Errorf("Multi-NIC configuration requires --multi-nic")
		}
		return nil
	}
	if ci.BindAddr != nil {
		return fmt.Errorf("--multi-nic cannot be used with --bind")
	}
	if len(ci.MultiNICInterfaces) == 0 {
		return fmt.Errorf("--multi-nic requires --multi-nic-interfaces")
	}
	seen := make(map[string]bool)
	for _, name := range ci.MultiNICInterfaces {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" {
			return fmt.Errorf("--multi-nic-interfaces contains an empty interface")
		}
		if seen[name] {
			return fmt.Errorf("--multi-nic-interfaces contains duplicate interface %q", name)
		}
		seen[name] = true
	}
	if ci.MultiNICPolicy != "round-robin" && ci.MultiNICPolicy != "weighted-round-robin" {
		return fmt.Errorf("--multi-nic-policy must be round-robin or weighted-round-robin")
	}
	if ci.MultiNICPolicy == "weighted-round-robin" && len(ci.MultiNICWeights) == 0 {
		return fmt.Errorf("weighted-round-robin requires --multi-nic-weights")
	}
	if len(ci.MultiNICWeights) != 0 && len(ci.MultiNICWeights) != len(ci.MultiNICInterfaces) {
		return fmt.Errorf("--multi-nic-weights requires one weight per interface")
	}
	for _, text := range ci.MultiNICWeights {
		weight, err := strconv.Atoi(text)
		if err != nil || weight < 1 || weight > 10000 {
			return fmt.Errorf("--multi-nic-weights: %q must be an integer in 1..10000", text)
		}
		if ci.MultiNICPolicy == "round-robin" && weight != 1 {
			return fmt.Errorf("--multi-nic-weights other than 1 require --multi-nic-policy weighted-round-robin")
		}
	}
	if runtime.GOOS != "windows" {
		return fmt.Errorf("--multi-nic currently supports Windows IPv4 TCP only")
	}
	return nil
}
