package sbi

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/internal/logger"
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
	var notification models.Amf_Comm_N1N2MsgTxfrFailureNotification
	requestBody, err := c.GetRawData()
	if err == nil {
		err = openapi.Deserialize(&notification, requestBody, c.ContentType())
	}
	if err != nil || notification.Cause == "" || notification.N1n2MsgDataUri == "" {
		detail := "cause and n1n2MsgDataUri are required"
		if err != nil {
			detail = err.Error()
		}
		logger.PduSessLog.Warnf("N1N2 transfer failure notification: %s", detail)
		c.JSON(http.StatusBadRequest, models.ProblemDetails{
			Status: http.StatusBadRequest,
			Cause:  "MANDATORY_IE_MISSING",
			Detail: detail,
		})
		return
	}

	smContextRef := c.Param("smContextRef")
	if smf_context.GetSMContextByRef(smContextRef) == nil {
		logger.PduSessLog.Warnf("N1N2 transfer failure notification for unknown SM context[%s]", smContextRef)
		c.JSON(http.StatusNotFound, models.ProblemDetails{
			Status: http.StatusNotFound,
			Cause:  "CONTEXT_NOT_FOUND",
			Detail: "SM context not found",
		})
		return
	}

	logger.PduSessLog.Warnf(
		"N1N2 transfer failed for SM context[%s]: cause[%s], N1N2 message[%s]",
		smContextRef, notification.Cause, notification.N1n2MsgDataUri,
	)
	c.Status(http.StatusNoContent)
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
