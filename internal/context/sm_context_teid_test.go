package context_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/util/idgenerator"
)

func TestNewSMContextRollsBackPartialTEIDs(t *testing.T) {
	previous := smf_context.TeidGenerator
	t.Cleanup(func() { smf_context.TeidGenerator = previous })
	for available := 0; available < 4; available++ {
		t.Run(fmt.Sprintf("%d available", available), func(t *testing.T) {
			smf_context.TeidGenerator = idgenerator.NewGenerator(1, 4)
			for i := available; i < 4; i++ {
				_, err := smf_context.GenerateTEID()
				require.NoError(t, err)
			}

			const supi = "imsi-208930000001642"
			require.Nil(t, smf_context.NewSMContext(supi, 1))
			require.Nil(t, smf_context.GetSMContextById(supi, 1))
			for i := 0; i < available; i++ {
				_, err := smf_context.GenerateTEID()
				require.NoError(t, err)
			}
		})
	}
}
