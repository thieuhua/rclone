package fs

import (
	"net"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateMultiNIC(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*ConfigInfo)
		want string
	}{
		{"disabled", func(c *ConfigInfo) {}, ""},
		{"interfaces without enable", func(c *ConfigInfo) { c.MultiNICInterfaces = []string{"Wi-Fi"} }, "requires --multi-nic"},
		{"weights without enable", func(c *ConfigInfo) { c.MultiNICWeights = []string{"1"} }, "requires --multi-nic"},
		{"policy without enable", func(c *ConfigInfo) { c.MultiNICPolicy = "weighted-round-robin" }, "requires --multi-nic"},
		{"no interfaces", func(c *ConfigInfo) { c.MultiNIC = true }, "--multi-nic-interfaces"},
		{"empty interface", func(c *ConfigInfo) { c.MultiNIC = true; c.MultiNICInterfaces = []string{" "} }, "empty"},
		{"duplicate", func(c *ConfigInfo) { c.MultiNIC = true; c.MultiNICInterfaces = []string{"Wi-Fi", "wi-fi"} }, "duplicate"},
		{"bind conflict", func(c *ConfigInfo) {
			c.MultiNIC = true
			c.MultiNICInterfaces = []string{"Wi-Fi"}
			c.BindAddr = net.IPv4zero
		}, "--bind"},
		{"unknown policy", func(c *ConfigInfo) {
			c.MultiNIC = true
			c.MultiNICInterfaces = []string{"Wi-Fi"}
			c.MultiNICPolicy = "fastest"
		}, "--multi-nic-policy"},
		{"unequal RR weights", func(c *ConfigInfo) {
			c.MultiNIC = true
			c.MultiNICInterfaces = []string{"a", "b"}
			c.MultiNICWeights = []string{"1", "2"}
		}, "weighted-round-robin"},
		{"missing weights", func(c *ConfigInfo) {
			c.MultiNIC = true
			c.MultiNICInterfaces = []string{"a"}
			c.MultiNICPolicy = "weighted-round-robin"
		}, "--multi-nic-weights"},
		{"bad weight count", func(c *ConfigInfo) {
			c.MultiNIC = true
			c.MultiNICInterfaces = []string{"a", "b"}
			c.MultiNICWeights = []string{"1"}
		}, "one weight"},
		{"zero weight", func(c *ConfigInfo) {
			c.MultiNIC = true
			c.MultiNICInterfaces = []string{"a"}
			c.MultiNICWeights = []string{"0"}
		}, "1..10000"},
		{"large weight", func(c *ConfigInfo) {
			c.MultiNIC = true
			c.MultiNICInterfaces = []string{"a"}
			c.MultiNICWeights = []string{"10001"}
		}, "1..10000"},
		{"bad weight", func(c *ConfigInfo) {
			c.MultiNIC = true
			c.MultiNICInterfaces = []string{"a"}
			c.MultiNICWeights = []string{"x"}
		}, "1..10000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &ConfigInfo{MultiNICPolicy: "round-robin"}
			tc.edit(c)
			err := c.ValidateMultiNIC()
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
	c := &ConfigInfo{MultiNIC: true, MultiNICInterfaces: []string{"Wi-Fi"}, MultiNICPolicy: "round-robin"}
	if runtime.GOOS == "windows" {
		require.NoError(t, c.ValidateMultiNIC())
		c.MultiNICPolicy = "weighted-round-robin"
		c.MultiNICWeights = []string{"3"}
		require.NoError(t, c.ValidateMultiNIC())
	} else {
		require.ErrorContains(t, c.ValidateMultiNIC(), "Windows")
	}
}

func TestMultiNICCommaSeparatedOptions(t *testing.T) {
	c := &ConfigInfo{}
	require.NoError(t, c.MultiNICInterfaces.Set("Wi-Fi,Wi-Fi 2"))
	require.Equal(t, CommaSepList{"Wi-Fi", "Wi-Fi 2"}, c.MultiNICInterfaces)
	require.NoError(t, c.MultiNICWeights.Set("3,1"))
	require.Equal(t, CommaSepList{"3", "1"}, c.MultiNICWeights)
}
