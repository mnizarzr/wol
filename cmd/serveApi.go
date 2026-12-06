package cmd

import (
	"log"
	"net/http"

	"github.com/mnizarzr/wol/config"
	"github.com/mnizarzr/wol/magicpacket"
	"github.com/spf13/cobra"
)

func init() {
	rootCmd.AddCommand(serveApiCmd)
}

var serveApiCmd = &cobra.Command{
	Use:   "serveApi",
	Short: "Serve a minimal API to wake up machines",
	Long:  "Serve a minimal API that accepts MAC addresses and sends wake-up packets",
	Args:  cobra.NoArgs,
	Run: func(cmd *cobra.Command, args []string) {
		log.Printf("API listening on %s", cfg.Server.Listen)
		err := newHTTPServer(cfg.Server.Listen, apiRoutes(cfg, broadcastWake)).ListenAndServe()
		if err != nil {
			cobra.CheckErr(err)
		}
	},
}

const maxAPIBody = 1 << 20 // 1 MiB

func apiRoutes(c *config.Config, wake waker) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /wake", handleApiWake(c, wake))
	return mux
}

func handleApiWake(c *config.Config, wake waker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			MacAddress string `json:"mac_address"`
		}
		if status, errMsg := decodeJSONBody(r, &request); status != 0 {
			http.Error(w, errMsg, status)
			return
		}

		if request.MacAddress == "" {
			http.Error(w, "MAC address is required", http.StatusBadRequest)
			return
		}

		mac, err := magicpacket.ParseMAC(request.MacAddress)
		if err != nil {
			http.Error(w, "Invalid MAC address format", http.StatusBadRequest)
			return
		}

		addr := c.Broadcast.Addr()
		log.Printf("Sending magic packet to %s via %s", mac, addr)
		if err := wake(mac, addr); err != nil {
			log.Printf("Error sending magic packet: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		w.WriteHeader(http.StatusNoContent)
	}
}
