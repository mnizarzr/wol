package cmd

import (
	"fmt"
	"log"
	"net"
	"slices"
	"strings"

	"github.com/mnizarzr/wol/config"
	"github.com/mnizarzr/wol/magicpacket"
	"github.com/spf13/cobra"
)

func init() {
	rootCmd.AddCommand(sendCmd)

	sendCmd.Flags().StringP("mac", "m", "", "MAC address of the device to wake up or put to sleep.")
	sendCmd.Flags().StringP("name", "n", "", "Name of the device to wake up or put to sleep.")
	sendCmd.Flags().StringP("broadcast", "b", "", "Broadcast address to send the magic packet to (overrides config)")
	sendCmd.Flags().IntP("port", "p", 0, "UDP port to send the magic packet to (overrides config)")
}

type sendOptions struct {
	action       string
	mac          string
	hasMAC       bool
	name         string
	hasName      bool
	broadcast    string
	hasBroadcast bool
	port         int
	hasPort      bool
}

var sendCmd = &cobra.Command{
	Use:   "send <action>",
	Short: "Send a magic packet to specified mac address",
	Long:  "Send a magic packet to wake up a device on the network using the specified mac address",
	Args:  cobra.ExactArgs(1),
	PreRunE: func(cmd *cobra.Command, args []string) error {
		// Only one of the flags should be specified
		if cmd.Flags().Changed("mac") == cmd.Flags().Changed("name") {
			return fmt.Errorf("either --mac or --name must be specified")
		}
		return nil
	},
	Run: func(cmd *cobra.Command, args []string) {
		macVal, err := cmd.Flags().GetString("mac")
		cobra.CheckErr(err)
		nameVal, err := cmd.Flags().GetString("name")
		cobra.CheckErr(err)
		broadcastVal, err := cmd.Flags().GetString("broadcast")
		cobra.CheckErr(err)
		portVal, err := cmd.Flags().GetInt("port")
		cobra.CheckErr(err)

		opts := sendOptions{
			action:       args[0],
			mac:          macVal,
			hasMAC:       cmd.Flags().Changed("mac"),
			name:         nameVal,
			hasName:      cmd.Flags().Changed("name"),
			broadcast:    broadcastVal,
			hasBroadcast: cmd.Flags().Changed("broadcast"),
			port:         portVal,
			hasPort:      cmd.Flags().Changed("port"),
		}
		cobra.CheckErr(executeSend(cfg, broadcastWake, opts))
	},
}

func executeSend(c *config.Config, wake waker, opts sendOptions) error {
	if opts.action != "wake" && opts.action != "sleep" {
		return fmt.Errorf("action must be wake or sleep, got %q", opts.action)
	}
	if opts.hasMAC == opts.hasName {
		return fmt.Errorf("either --mac or --name must be specified")
	}

	var macAddr net.HardwareAddr
	// Default to the global broadcast target; the --name path may refine it
	// with the machine's per-machine override.
	broadcast := c.Broadcast

	switch {
	case opts.hasMAC:
		var err error
		macAddr, err = magicpacket.ParseMAC(opts.mac)
		if err != nil {
			return err
		}
	case opts.hasName:
		machine, err := c.MachineByName(opts.name)
		if err != nil {
			return err
		}
		macAddr, err = machine.HardwareAddr()
		if err != nil {
			return err
		}
		broadcast = c.BroadcastFor(machine)
	}

	if opts.action == "sleep" {
		macAddr = reverseMac(macAddr)
	}

	// Command-line flags take precedence over config.
	if opts.hasBroadcast {
		broadcast.Address = opts.broadcast
	}
	if opts.hasPort {
		broadcast.Port = opts.port
	}
	if strings.TrimSpace(broadcast.Address) == "" {
		return fmt.Errorf("broadcast address must not be empty")
	}
	if broadcast.Port < 1 || broadcast.Port > 65535 {
		return fmt.Errorf("broadcast port must be between 1 and 65535, got %d", broadcast.Port)
	}

	addr := broadcast.Addr()
	log.Printf("Sending magic packet to %s via %s (action: %s)", macAddr, addr, opts.action)
	if err := wake(macAddr, addr); err != nil {
		return err
	}

	log.Printf("Magic packet sent for %s action", opts.action)
	return nil
}

// reverseMac returns a copy of addr with its bytes reversed (used for Sleep-on-LAN).
func reverseMac(addr net.HardwareAddr) net.HardwareAddr {
	reversed := slices.Clone(addr)
	slices.Reverse(reversed)
	return reversed
}
