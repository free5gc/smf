package processor

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	nasie "github.com/free5gc/nas/ie"
	"github.com/free5gc/nas/message"
	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/util/idgenerator"
)

func TestCreateSMContextRejectsTEIDExhaustion(t *testing.T) {
	previous := smf_context.TeidGenerator
	t.Cleanup(func() { smf_context.TeidGenerator = previous })
	p := newPSIMismatchTestProcessor(t)
	smf_context.TeidGenerator = idgenerator.NewGenerator(1, 3)

	rec := sendPSIMismatchCreate(t, p, 7, 7)
	require.Equal(t, http.StatusForbidden, rec.Code)
	var rsp models.PostSmContextsResponse403
	require.NoError(t, openapi.Deserialize(&rsp, rec.Body.Bytes(), rec.Header().Get("Content-Type")))
	require.Equal(t, "N1_SM_ERROR", rsp.JsonData.Error.Cause)
	require.NotNil(t, rsp.BinaryDataN1SmMessage)
	gsm, err := message.ParseGSM(rsp.BinaryDataN1SmMessage.Content)
	require.NoError(t, err)
	reject, ok := gsm.(*message.PDUSessEstRej)
	require.True(t, ok)
	require.Equal(t, nasie.Cause5GSM_InsufRsrc, reject.Cause5GSM.Value)
	require.Nil(t, smf_context.GetSMContextById(psiMismatchTestSupi, 7))
}
