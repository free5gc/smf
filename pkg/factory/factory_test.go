package factory_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/free5gc/smf/pkg/factory"
)

func TestReadUERoutingConfig(t *testing.T) {
	const valid = `info:
  version: 1.0.7
ueRoutingInfo:
  UE1:
    topology:
      - A: gNB1
        B: UPF1
    members:
      - imsi-208930000000003
`
	for _, tc := range []struct {
		name    string
		config  string
		wantErr bool
	}{
		{"valid", valid, false},
		{"missing info", "{}", true},
		{"invalid member", valid + "      - invalid\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "uerouting.yaml")
			require.NoError(t, os.WriteFile(path, []byte(tc.config), 0o600))

			cfg, err := factory.ReadUERoutingConfig(path)
			if tc.wantErr {
				require.EqualError(t, err, "Config validate Error")
				require.Nil(t, cfg)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []string{"imsi-208930000000003"}, cfg.UERoutingInfo["UE1"].Members)
		})
	}
}
