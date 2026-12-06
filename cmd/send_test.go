package cmd

import (
	"net"
	"path/filepath"
	"testing"

	"github.com/mnizarzr/wol/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReverseMac(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"01:02:03:04:05:06", "06:05:04:03:02:01"},
		{"aa-bb-cc-dd-ee-ff", "ff:ee:dd:cc:bb:aa"},
		{"00:00:00:00:00:00", "00:00:00:00:00:00"},
	}
	for _, tt := range tests {
		in := mustParseMAC(t, tt.in)
		want := mustParseMAC(t, tt.want)
		got := reverseMac(in)
		assert.Equal(t, want, got, "in=%q", tt.in)
		assert.NotEqual(t, []byte(nil), got)
	}
}

func TestExecuteSend(t *testing.T) {
	baseCfg := func() *config.Config {
		return &config.Config{
			Broadcast: config.Broadcast{Address: "255.255.255.255", Port: 9},
			Machines: []config.Machine{
				{
					Name:      "nas",
					Mac:       "01:02:03:04:05:06",
					Broadcast: &config.Broadcast{Address: "192.168.1.255"},
				},
				{
					Name: "desktop",
					Mac:  "0a:0b:0c:0d:0e:0f",
				},
			},
		}
	}

	t.Run("wake by name honors per-machine broadcast", func(t *testing.T) {
		var gotMac net.HardwareAddr
		var gotAddr string
		wake := func(mac net.HardwareAddr, addr string) error {
			gotMac, gotAddr = mac, addr
			return nil
		}
		err := executeSend(baseCfg(), wake, sendOptions{action: "wake", name: "nas", hasName: true})
		require.NoError(t, err)
		assert.Equal(t, mustParseMAC(t, "01:02:03:04:05:06"), gotMac)
		assert.Equal(t, "192.168.1.255:9", gotAddr)
	})

	t.Run("cli flags override per-machine and global broadcast", func(t *testing.T) {
		var gotAddr string
		wake := func(mac net.HardwareAddr, addr string) error {
			gotAddr = addr
			return nil
		}
		err := executeSend(baseCfg(), wake, sendOptions{
			action:       "wake",
			name:         "nas",
			hasName:      true,
			broadcast:    "10.0.0.255",
			hasBroadcast: true,
			port:         7,
			hasPort:      true,
		})
		require.NoError(t, err)
		assert.Equal(t, "10.0.0.255:7", gotAddr)
	})

	t.Run("sleep by mac reverses MAC", func(t *testing.T) {
		var gotMac net.HardwareAddr
		var gotAddr string
		wake := func(mac net.HardwareAddr, addr string) error {
			gotMac, gotAddr = mac, addr
			return nil
		}
		err := executeSend(baseCfg(), wake, sendOptions{
			action: "sleep",
			mac:    "01:02:03:04:05:06",
			hasMAC: true,
		})
		require.NoError(t, err)
		assert.Equal(t, mustParseMAC(t, "06:05:04:03:02:01"), gotMac)
		assert.Equal(t, "255.255.255.255:9", gotAddr)
	})

	t.Run("validation errors", func(t *testing.T) {
		called := false
		wake := func(mac net.HardwareAddr, addr string) error {
			called = true
			return nil
		}
		cases := []struct {
			name string
			opts sendOptions
		}{
			{
				name: "invalid action",
				opts: sendOptions{action: "reboot", mac: "01:02:03:04:05:06", hasMAC: true},
			},
			{
				name: "neither mac nor name",
				opts: sendOptions{action: "wake"},
			},
			{
				name: "both mac and name",
				opts: sendOptions{action: "wake", mac: "01:02:03:04:05:06", hasMAC: true, name: "nas", hasName: true},
			},
			{
				name: "8-byte mac",
				opts: sendOptions{action: "wake", mac: "01:02:03:04:05:06:07:08", hasMAC: true},
			},
			{
				name: "empty broadcast override",
				opts: sendOptions{action: "wake", mac: "01:02:03:04:05:06", hasMAC: true, broadcast: "", hasBroadcast: true},
			},
			{
				name: "invalid port override",
				opts: sendOptions{action: "wake", mac: "01:02:03:04:05:06", hasMAC: true, port: 70000, hasPort: true},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				err := executeSend(baseCfg(), wake, tc.opts)
				require.Error(t, err)
				assert.False(t, called)
			})
		}
	})
}

func TestVersionSkipsMissingConfig(t *testing.T) {
	prevCfgFile := cfgFile
	t.Cleanup(func() { cfgFile = prevCfgFile })

	cfgFile = filepath.Join(t.TempDir(), "does-not-exist.yaml")
	require.NotNil(t, rootCmd.PersistentPreRunE)
	require.NoError(t, rootCmd.PersistentPreRunE(versionCmd, nil))
}
