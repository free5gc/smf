package sbi

import (
	"mime"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/models"
	"github.com/free5gc/smf/internal/logger"
	"github.com/free5gc/util/metrics/sbi"
)

func (s *Server) getCallbackRoutes() []Route {
	return []Route{
		{
			Name:    "SmPolicyUpdateNotification",
			Method:  http.MethodPost,
			Pattern: "/sm-policies/:smContextRef/update",
			APIFunc: s.HTTPSmPolicyUpdateNotification,
			// TS 29.512 4.2.3.2: Npcf_SMPolicyControl_UpdateNotify.
			IsNotification: true,
		},
		{
			Name:    "SmPolicyControlTerminationRequestNotification",
			Method:  http.MethodPost,
			Pattern: "/sm-policies/:smContextRef/terminate",
			APIFunc: s.SmPolicyControlTerminationRequestNotification,
			// TS 29.512 4.2.3.3: termination is part of UpdateNotify.
			IsNotification: true,
		},
		{
			Name:    "AmfEventNotification",
			Method:  http.MethodPost,
			Pattern: "/amf-events/:smContextRef",
			APIFunc: s.HTTPAmfEventNotification,
			// TS 29.518 5.3.2.4: Namf_EventExposure Notify.
			IsNotification: true,
		},
		{
			Name:    "N1N2TransferFailureNotification",
			Method:  http.MethodPost,
			Pattern: "/n1n2-failures/:smContextRef",
			APIFunc: s.HTTPN1N2TransferFailureNotification,
			// TS 29.518 6.1.5.6: Namf_Communication N1N2 transfer failure Notify.
			IsNotification: true,
		},
		{
			Name:    "ChargingNotification",
			Method:  http.MethodPost,
			Pattern: "/:notifyUri",
			APIFunc: s.HTTPChargingNotification,
			// TS 32.290 6.2.2/6.2.5: Notify for an implicit charging subscription.
			IsNotification: true,
		},
	}
}

func (s *Server) HTTPN1N2TransferFailureNotification(c *gin.Context) {
	mediaType, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if err != nil || mediaType != APPLICATION_JSON {
		writeN1N2Problem(c, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE", "Expected application/json")
		return
	}

	var notification *models.Amf_Comm_N1N2MsgTxfrFailureNotification
	body, err := c.GetRawData()
	if err != nil || openapi.Deserialize(&notification, body, mediaType) != nil || notification == nil {
		writeN1N2Problem(c, http.StatusBadRequest, "INVALID_MSG_FORMAT", "Expected a JSON notification object")
		return
	}
	// TS 29.500 Table 5.2.7.2-1, note 1: identify each missing IE.
	var missing []models.InvalidParam
	if notification.Cause == "" {
		missing = append(missing, models.InvalidParam{Param: "/cause"})
	}
	if notification.N1n2MsgDataUri == "" {
		missing = append(missing, models.InvalidParam{Param: "/n1n2MsgDataUri"})
	}
	if len(missing) > 0 {
		writeN1N2Problem(c, http.StatusBadRequest, "MANDATORY_IE_MISSING", "Missing required notification fields", missing...)
		return
	}

	s.Processor().HandleN1N2TransferFailureNotification(c, c.Param("smContextRef"), *notification)
}

func writeN1N2Problem(c *gin.Context, status int, cause, detail string, invalidParams ...models.InvalidParam) {
	c.Set(sbi.IN_PB_DETAILS_CTX_STR, cause)
	c.Header("Content-Type", "application/problem+json")
	c.JSON(status, models.ProblemDetails{
		Status: int32(status), Cause: cause, Detail: detail, InvalidParams: invalidParams,
	})
}

// SubscriptionsPost -
func (s *Server) HTTPSmPolicyUpdateNotification(c *gin.Context) {
	var request models.Pcf_SMPolCtrl_SmPolicyNotification

	reqBody, err := c.GetRawData()
	if err != nil {
		logger.PduSessLog.Errorln("GetRawData failed")
	}

	err = openapi.Deserialize(&request, reqBody, c.ContentType())
	if err != nil {
		logger.PduSessLog.Errorln("Deserialize request failed")
	}

	smContextRef := c.Params.ByName("smContextRef")
	s.Processor().HandleSMPolicyUpdateNotify(c, request, smContextRef)
}

func (s *Server) SmPolicyControlTerminationRequestNotification(c *gin.Context) {
	c.JSON(http.StatusNotImplemented, gin.H{})
}

func (s *Server) HTTPChargingNotification(c *gin.Context) {
	var req models.Chf_ConvCharging_ChargingNotifyRequest

	requestBody, err := c.GetRawData()
	if err != nil {
		logger.PduSessLog.Errorln("GetRawData failed")
	}

	err = openapi.Deserialize(&req, requestBody, APPLICATION_JSON)
	if err != nil {
		logger.PduSessLog.Errorln("Deserialize request failed")
	}

	notifyURI := c.Params.ByName("notifyUri")
	uriparts := strings.SplitN(notifyURI, "_", 2)
	if len(uriparts) != 2 || uriparts[0] != "notify" || uriparts[1] == "" {
		logger.PduSessLog.Warnf("Invalid notifyUri format: %s", notifyURI)
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid notifyUri format"})
		return
	}

	smContextRef := uriparts[1]

	s.Processor().HandleChargingNotification(c, req, smContextRef)
}

// HTTPAmfEventNotification receives the notifications of the one-time AMF event subscriptions made
// for the access network information requested by the PCF (TS 29.512 clause 4.2.4.9), when the AMF
// could not provide it immediately.
func (s *Server) HTTPAmfEventNotification(c *gin.Context) {
	var notification models.Amf_EvtExpos_AmfEventNotification
	reqBody, err := c.GetRawData()
	if err == nil {
		err = openapi.Deserialize(&notification, reqBody, c.ContentType())
	}
	if err != nil {
		logger.PduSessLog.Warnf("AMF event notification: %v", err)
		c.JSON(http.StatusBadRequest, models.ProblemDetails{
			Status: http.StatusBadRequest,
			Cause:  "MANDATORY_IE_INCORRECT",
			Detail: err.Error(),
		})
		return
	}
	s.Processor().HandleAmfEventNotification(c, c.Params.ByName("smContextRef"), notification)
}
