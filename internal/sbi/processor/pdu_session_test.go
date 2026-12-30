package processor_test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/h2non/gock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	nasie "github.com/free5gc/nas/ie"
	"github.com/free5gc/nas/message"
	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/mediatype/multipart"
	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/internal/sbi/consumer"
	"github.com/free5gc/smf/internal/sbi/processor"
	PDUSession_errors "github.com/free5gc/smf/pkg/errors"
	"github.com/free5gc/smf/pkg/factory"
	"github.com/free5gc/smf/pkg/service"
	"github.com/free5gc/util/httpwrapper"
)

var userPlaneConfig = factory.UserPlaneInformation{
	UPNodes: map[string]*factory.UPNode{
		"GNodeB": {
			Type: "AN",
		},
		"UPF1": {
			Type:   "UPF",
			NodeID: "192.168.179.1",
			SNssaiInfos: []*factory.SnssaiUpfInfoItem{
				{
					SNssai: &models.Snssai{
						Sst: 1,
						Sd:  "112232",
					},
					DnnUpfInfoList: []*factory.DnnUpfInfoItem{
						{
							Dnn: "internet",
							Pools: []*factory.UEIPPool{
								{Cidr: "10.60.0.0/16"},
							},
						},
					},
				},
			},
			InterfaceUpfInfoList: []*factory.InterfaceUpfInfoItem{
				{
					InterfaceType: "N3",
					Endpoints: []string{
						"127.0.0.8",
					},
					NetworkInstances: []string{"internet"},
				},
			},
		},
	},
	Links: []*factory.UPLink{
		{
			A: "GNodeB",
			B: "UPF1",
		},
	},
}

var testConfig = factory.Config{
	Info: &factory.Info{
		Version:     "1.0.0",
		Description: "SMF procdeure test configuration",
	},
	Configuration: &factory.Configuration{
		SmfName: "SMF Procedure Test",
		Sbi: &factory.Sbi{
			Scheme:       "http",
			RegisterIPv4: "127.0.0.1",
			BindingIPv4:  "127.0.0.1",
			Port:         8000,
		},
		PFCP: &factory.PFCP{
			ListenAddr:   "127.0.0.1",
			ExternalAddr: "127.0.0.1",
			NodeID:       "127.0.0.1",
		},
		NrfUri:               "http://127.0.0.10:8000",
		UserPlaneInformation: userPlaneConfig,
		ServiceNameList: []string{
			"nsmf-pdusession",
			"nsmf-event-exposure",
			"nsmf-oam",
		},
		SNssaiInfo: []*factory.SnssaiInfoItem{
			{
				SNssai: &models.Snssai{
					Sst: 1,
					Sd:  "112232",
				},
				DnnInfos: []*factory.SnssaiDnnInfoItem{
					{
						Dnn: "internet",
						DNS: &factory.DNS{
							IPv4Addr: "8.8.8.8",
							IPv6Addr: "2001:4860:4860::8888",
						},
					},
				},
			},
		},
	},
}

func initConfig() {
	if err := smf_context.InitSmfContext(&testConfig); err != nil {
		panic(err)
	}
	factory.SmfConfig = &testConfig
}

func initDiscUDMStubNRF() {
	searchResult := &models.Nrf_NFDisc_SearchResult{
		ValidityPeriod: 100,
		NfInstances: []models.Nrf_NFDisc_NFProfile{
			{
				NfInstanceId: "smf-unit-testing",
				NfType:       "UDM",
				NfStatus:     "REGISTERED",
				PlmnList: []models.PlmnId{
					{
						Mcc: "208",
						Mnc: "93",
					},
				},
				Ipv4Addresses: []string{
					"127.0.0.3",
				},
				NfServices: []models.Nrf_NFDisc_NFService{
					{
						ServiceInstanceId: "0",
						ServiceName:       "nudm-sdm",
						Versions: []models.Nrf_NFMgmt_NFServiceVersion{
							{
								ApiVersionInUri: "v1",
								ApiFullVersion:  "1.0.0",
							},
						},
						Scheme:          "http",
						NfServiceStatus: "REGISTERED",
						IpEndPoints: []models.Nrf_NFMgmt_IpEndPoint{
							{
								Ipv4Address: "127.0.0.3",
								Transport:   "TCP",
								Port:        8000,
							},
						},
					},
					{
						ServiceInstanceId: "1",
						ServiceName:       "nudm-uecm",
						Versions: []models.Nrf_NFMgmt_NFServiceVersion{
							{
								ApiVersionInUri: "v1",
								ApiFullVersion:  "1.0.0",
							},
						},
						Scheme:          "http",
						NfServiceStatus: "REGISTERED",
						IpEndPoints: []models.Nrf_NFMgmt_IpEndPoint{
							{
								Ipv4Address: "127.0.0.3",
								Transport:   "TCP",
								Port:        8000,
							},
						},
					},
				},
			},
		},
	}

	gock.New("http://127.0.0.10:8000"+factory.NrfDiscUriPrefix).
		Get("/nf-instances").
		MatchParam("target-nf-type", "UDM").
		MatchParam("requester-nf-type", "SMF").
		Reply(http.StatusOK).
		JSON(searchResult)
}

func initDiscPCFStubNRF() {
	searchResult := &models.Nrf_NFDisc_SearchResult{
		ValidityPeriod: 100,
		NfInstances: []models.Nrf_NFDisc_NFProfile{
			{
				NfInstanceId: "smf-unit-testing",
				NfType:       "PCF",
				NfStatus:     "REGISTERED",
				PlmnList: []models.PlmnId{
					{
						Mcc: "208",
						Mnc: "93",
					},
				},
				Ipv4Addresses: []string{
					"127.0.0.7",
				},
				PcfInfo: &models.Nrf_NFMgmt_PcfInfo{
					DnnList: []string{
						"free5gc",
						"internet",
					},
				},
				NfServices: []models.Nrf_NFDisc_NFService{
					{
						ServiceInstanceId: "1",
						ServiceName:       "npcf-smpolicycontrol",
						Versions: []models.Nrf_NFMgmt_NFServiceVersion{
							{
								ApiVersionInUri: "v1",
								ApiFullVersion:  "1.0.0",
							},
						},
						Scheme:          "http",
						NfServiceStatus: "REGISTERED",
						IpEndPoints: []models.Nrf_NFMgmt_IpEndPoint{
							{
								Ipv4Address: "127.0.0.7",
								Transport:   "TCP",
								Port:        8000,
							},
						},
					},
				},
			},
		},
	}

	gock.New("http://127.0.0.10:8000"+factory.NrfDiscUriPrefix).
		Get("/nf-instances").
		MatchParam("target-nf-type", "PCF").
		MatchParam("requester-nf-type", "SMF").
		Reply(http.StatusOK).
		JSON(searchResult)
}

func initGetSMDataStubUDM() {
	SMSubscriptionData := []models.Udm_SDM_SessionManagementSubscriptionData{
		{
			SingleNssai: &models.Snssai{
				Sst: 1,
				Sd:  "112232",
			},
			DnnConfigurations: map[string]models.Udm_SDM_DnnConfiguration{
				"internet": {
					PduSessionTypes: &models.Udm_SDM_PduSessionTypes{
						DefaultSessionType: "IPV4",
						AllowedSessionTypes: []models.PduSessionType{
							"IPV4",
						},
					},
					SscModes: &models.Udm_SDM_SscModes{
						DefaultSscMode: "SSC_MODE_1",
						AllowedSscModes: []models.SscMode{
							"SSC_MODE_1",
							"SSC_MODE_2",
							"SSC_MODE_3",
						},
					},
					Var5gQosProfile: &models.SubscribedDefaultQos{
						Var5qi: 9,
						Arp: &models.Arp{
							PriorityLevel: 8,
						},
						PriorityLevel: 8,
					},
					SessionAmbr: &models.Ambr{
						Uplink:   "1000 Kbps",
						Downlink: "1000 Kbps",
					},
				},
			},
		},
	}

	gock.New("http://127.0.0.3:8000/"+factory.UdmSdmUriPrefix+"/imsi-208930000007487").
		Get("/sm-data").
		MatchParam("dnn", "internet").
		Reply(http.StatusOK).
		JSON(SMSubscriptionData)
}

func initSMPoliciesPostStubPCF() {
	stubSMPolicyCreate(nil)
}

func stubSMPolicyCreate(rules map[string]*models.Pcf_SMPolCtrl_PccRule) {
	smPolicyDecision := models.Pcf_SMPolCtrl_SmPolicyDecision{
		PccRules: rules,
		SessRules: map[string]*models.Pcf_SMPolCtrl_SessionRule{
			"SessRuleId-10": {
				AuthSessAmbr: &models.Ambr{
					Uplink:   "1000 Kbps",
					Downlink: "1000 Kbps",
				},
				AuthDefQos: &models.Pcf_SMPolCtrl_AuthorizedDefaultQos{
					Var5qi: 9,
					Arp: &models.Arp{
						PriorityLevel: 8,
					},
					PriorityLevel: 8,
				},
				SessRuleId: "SessRuleId-10",
			},
		},
		PolicyCtrlReqTriggers: []models.Pcf_SMPolCtrl_PolicyControlRequestTrigger{
			"PLMN_CH", "RES_MO_RE", "AC_TY_CH", "UE_IP_CH", "PS_DA_OFF",
			"DEF_QOS_CH", "SE_AMBR_CH", "QOS_NOTIF", "RAT_TY_CH",
		},
		SuppFeat: "000f",
	}

	gock.New("http://127.0.0.7:8000/"+factory.PcfSmpolicycontrolUriPrefix).
		Post("/sm-policies").
		Reply(http.StatusCreated).
		AddHeader("Location",
			"http://127.0.0.7:8000/"+factory.PcfSmpolicycontrolUriPrefix+"/sm-policies/imsi-208930000007487-10").
		JSON(smPolicyDecision)
}

func initDiscAMFStubNRF() {
	searchResult := &models.Nrf_NFDisc_SearchResult{
		ValidityPeriod: 100,
		NfInstances: []models.Nrf_NFDisc_NFProfile{
			{
				NfInstanceId: "smf-unit-testing",
				NfType:       "AMF",
				NfStatus:     "REGISTERED",
				PlmnList: []models.PlmnId{
					{
						Mcc: "208",
						Mnc: "93",
					},
				},
				Ipv4Addresses: []string{
					"127.0.0.18",
				},
				AmfInfo: &models.Nrf_NFMgmt_AmfInfo{
					AmfSetId:    "3f8",
					AmfRegionId: "ca",
				},
				NfServices: []models.Nrf_NFDisc_NFService{
					{
						ServiceInstanceId: "0",
						ServiceName:       "namf-comm",
						Versions: []models.Nrf_NFMgmt_NFServiceVersion{
							{
								ApiVersionInUri: "v1",
								ApiFullVersion:  "1.0.0",
							},
						},
						Scheme:          "http",
						NfServiceStatus: "REGISTERED",
						IpEndPoints: []models.Nrf_NFMgmt_IpEndPoint{
							{
								Ipv4Address: "127.0.0.18",
								Transport:   "TCP",
								Port:        8000,
							},
						},
					},
				},
			},
		},
	}

	gock.New("http://127.0.0.10:8000/"+factory.NrfDiscUriPrefix).
		Get("/nf-instances").
		MatchParam("target-nf-type", "AMF").
		MatchParam("requester-nf-type", "SMF").
		Reply(http.StatusOK).
		JSON(searchResult)
}

func initStubPFCP() {
	smfContext := smf_context.GetSelf()
	smfContext.PfcpContext, smfContext.PfcpCancelFunc = context.WithCancel(context.Background())
}

func buildPDUSessionEstablishmentRequest(pduSessID uint8, pti uint8, pduType uint8) []byte {
	pduEstReq := &message.PDUSessEstReq{
		PDUSessId: pduSessID,
		PTI:       pti,
		IntegrityProtectionMaxDataRate: &nasie.IntegrityProtectionMaxDataRate{
			Uplink:   0xff,
			Downlink: 0xff,
		},
		PDUSessType: &nasie.PDUSessType{Value: pduType},
	}

	if b, err := pduEstReq.MarshalBinary(); err != nil {
		panic(err)
	} else {
		return b
	}
}

func buildPDUSessionModificationRequest(pduSessID uint8, pti uint8) []byte {
	pduModReq := &message.PDUSessModReq{
		PDUSessId: pduSessID,
		PTI:       pti,
	}

	if b, err := pduModReq.MarshalBinary(); err != nil {
		panic(err)
	} else {
		return b
	}
}

func buildPDUSessionEstablishmentReject(pduSessID uint8, pti uint8, cause uint8) []byte {
	pduEstRej := &message.PDUSessEstRej{
		PDUSessId: pduSessID,
		PTI:       pti,
		Cause5GSM: &nasie.Cause5GSM{Value: cause},
	}

	if b, err := pduEstRej.MarshalBinary(); err != nil {
		panic(err)
	} else {
		return b
	}
}

func TestHandlePDUSessionSMContextCreate(t *testing.T) {
	// Activate Gock
	openapi.InterceptInnerHttp2Client(t, false)
	initConfig()
	initStubPFCP()

	// modify associate setup status
	allUPFs := smf_context.GetSelf().UserPlaneInformation.UPFs
	for _, upfNode := range allUPFs {
		upfNode.UPF.EstablishAssociation(context.Background())
	}

	testCases := []struct {
		initFuncs       []func()
		request         models.PostSmContextsRequestBody
		paramStr        string
		resultStr       string
		responseBody    any
		expectedHTTPRsp *httpwrapper.Response
	}{
		{
			initFuncs: []func(){initDiscUDMStubNRF, initDiscPCFStubNRF, initSMPoliciesPostStubPCF, initDiscAMFStubNRF},
			request: models.PostSmContextsRequestBody{
				BinaryDataN1SmMessage: &multipart.RelatedContent{
					ContentID: "GSM_NAS", Content: buildPDUSessionModificationRequest(10, 1),
				},
			},
			paramStr:     "input wrong GSM Message type\n",
			resultStr:    "PDUSessionSMContextCreate should fail due to wrong GSM type\n",
			responseBody: &models.PostSmContextsResponse403{},
			expectedHTTPRsp: &httpwrapper.Response{
				Header: nil,
				Status: http.StatusForbidden,
				Body: models.PostSmContextsResponse403{
					JsonData: &models.Smf_PDUSess_SmContextCreateError{
						Error: &PDUSession_errors.N1SmError,
					},
				},
			},
		},
		{
			initFuncs: []func(){
				initDiscUDMStubNRF, initDiscPCFStubNRF,
				initGetSMDataStubUDM, initSMPoliciesPostStubPCF, initDiscAMFStubNRF,
			},
			request: models.PostSmContextsRequestBody{
				JsonData: &models.Smf_PDUSess_SmContextCreateData{
					Supi:         "imsi-208930000007487",
					Pei:          "imeisv-1110000000000000",
					Gpsi:         "msisdn-0900000000",
					PduSessionId: 10,
					Dnn:          "internet",
					SNssai: &models.Snssai{
						Sst: 1,
						Sd:  "112232",
					},
					ServingNfId: "c8d0ee65-f466-48aa-a42f-235ec771cb52",
					Guami: &models.Guami{
						PlmnId: &models.PlmnIdNid{
							Mcc: "208",
							Mnc: "93",
						},
						AmfId: "cafe00",
					},
					AnType: "3GPP_ACCESS",
					ServingNetwork: &models.PlmnIdNid{
						Mcc: "208",
						Mnc: "93",
					},
				},
				BinaryDataN1SmMessage: &multipart.RelatedContent{
					ContentID: "GSM_NAS", Content: buildPDUSessionEstablishmentRequest(10, 2, nasie.PDUSessType_IPv6),
				},
			},
			paramStr:     "try request the IPv6 PDU session\n",
			resultStr:    "Reject IPv6 PDU Session and respond error\n",
			responseBody: &models.PostSmContextsResponse403{},
			expectedHTTPRsp: &httpwrapper.Response{
				Header: nil,
				Status: http.StatusForbidden,
				Body: models.PostSmContextsResponse403{
					JsonData: &models.Smf_PDUSess_SmContextCreateError{
						Error: &models.Smf_PDUSess_ExtProblemDetails{
							Title:  "Invalid N1 Message",
							Status: http.StatusForbidden,
							Detail: "N1 Message Error",
							Cause:  "N1_SM_ERROR",
						},
						N1SmMsg: &models.RefToBinaryData{ContentId: "GSM_NAS"},
					},
					BinaryDataN1SmMessage: &multipart.RelatedContent{ContentID: "GSM_NAS", Content: buildPDUSessionEstablishmentReject(
						10, 2, nasie.Cause5GSM_PDUSessTypeIpv4OnlyAllowed)},
				},
			},
		},
		{
			initFuncs: []func(){
				initDiscUDMStubNRF, initDiscPCFStubNRF,
				initGetSMDataStubUDM, initSMPoliciesPostStubPCF, initDiscAMFStubNRF,
			},
			request: models.PostSmContextsRequestBody{
				JsonData: &models.Smf_PDUSess_SmContextCreateData{
					Supi:         "imsi-208930000007487",
					Pei:          "imeisv-1110000000000000",
					Gpsi:         "msisdn-0900000000",
					PduSessionId: 10,
					Dnn:          "internet",
					SNssai: &models.Snssai{
						Sst: 1,
						Sd:  "112232",
					},
					ServingNfId: "c8d0ee65-f466-48aa-a42f-235ec771cb52",
					Guami: &models.Guami{
						PlmnId: &models.PlmnIdNid{
							Mcc: "208",
							Mnc: "93",
						},
						AmfId: "cafe00",
					},
					AnType: "3GPP_ACCESS",
					ServingNetwork: &models.PlmnIdNid{
						Mcc: "208",
						Mnc: "93",
					},
				},
				BinaryDataN1SmMessage: &multipart.RelatedContent{
					ContentID: "GSM_NAS", Content: buildPDUSessionEstablishmentRequest(10, 3, nasie.PDUSessType_IPv4),
				},
			},
			paramStr:     "input correct PostSmContexts Request\n",
			resultStr:    "PDUSessionSMContextCreate should pass\n",
			responseBody: &models.PostSmContextsResponse201{},
			expectedHTTPRsp: &httpwrapper.Response{
				Header: nil,
				Status: http.StatusCreated,
				Body: models.PostSmContextsResponse201{
					JsonData: &models.Smf_PDUSess_SmContextCreatedData{
						SNssai: &models.Snssai{
							Sst: 1,
							Sd:  "112232",
						},
					},
				},
			},
		},
	}

	mockSmf := service.NewMockSmfAppInterface(gomock.NewController(t))
	consumer, err := consumer.NewConsumer(mockSmf)
	if err != nil {
		t.Fatalf("Failed to create consumer: %+v", err)
	}

	processor, err := processor.NewProcessor(mockSmf)
	if err != nil {
		t.Fatalf("Failed to create processor: %+v", err)
	}

	service.SMF = mockSmf

	mockSmf.EXPECT().Context().Return(smf_context.GetSelf()).AnyTimes()
	mockSmf.EXPECT().Consumer().Return(consumer).AnyTimes()

	for _, tc := range testCases {
		for _, initFunc := range tc.initFuncs {
			initFunc()
		}
		t.Run(tc.paramStr, func(t *testing.T) {
			httpRecorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(httpRecorder)

			processor.HandlePDUSessionSMContextCreate(c, tc.request, nil)

			httpResp := httpRecorder.Result()
			if errClose := httpResp.Body.Close(); errClose != nil {
				t.Fatalf("Failed to close response body: %+v", errClose)
			}

			rawBytes, errReadAll := io.ReadAll(httpResp.Body)
			if errReadAll != nil {
				t.Fatalf("Failed to read response body: %+v", errReadAll)
			}

			err = openapi.Deserialize(tc.responseBody, rawBytes, httpResp.Header.Get("Content-Type"))
			if err != nil {
				t.Fatalf("Failed to deserialize response body: %+v", err)
			}

			respBytes, errMarshal := json.Marshal(tc.responseBody)
			if errMarshal != nil {
				t.Fatalf("Failed to marshal actual response body: %+v", errMarshal)
			}

			expectedBytes, errMarshal := json.Marshal(tc.expectedHTTPRsp.Body)
			if errMarshal != nil {
				t.Fatalf("Failed to marshal expected response body: %+v", errMarshal)
			}

			require.Equal(t, tc.expectedHTTPRsp.Status, httpResp.StatusCode)
			require.Equal(t, expectedBytes, respBytes)

			// wait for another go-routine to execute following procedure
			time.Sleep(100 * time.Millisecond)

			createData := tc.request.JsonData
			if createData != nil {
				var ref string
				if ref, err = smf_context.ResolveRef(createData.Supi,
					createData.PduSessionId); err == nil {
					smf_context.RemoveSMContext(ref)
				}
			}
		})
	}
}

func TestHandlePDUSessionSMContextCreate_InvalidDnnSnssaiInputs(t *testing.T) {
	openapi.InterceptInnerHttp2Client(t, false)
	initConfig()
	initStubPFCP()

	allUPFs := smf_context.GetSelf().UserPlaneInformation.UPFs
	for _, upfNode := range allUPFs {
		upfNode.UPF.EstablishAssociation(context.Background())
	}

	type input struct {
		dnn    string
		snssai *models.Snssai
		pti    uint8
	}

	testCases := []struct {
		name  string
		input input
	}{
		{
			name: "DNN empty equals nil-case",
			input: input{
				dnn: "",
				snssai: &models.Snssai{
					Sst: 1,
					Sd:  "112232",
				},
				pti: 7,
			},
		},
		{
			name: "SNssai nil",
			input: input{
				dnn:    "internet",
				snssai: nil,
				pti:    8,
			},
		},
		{
			name: "SD empty equals nil-case",
			input: input{
				dnn: "internet",
				snssai: &models.Snssai{
					Sst: 1,
					Sd:  "",
				},
				pti: 9,
			},
		},
	}

	mockSmf := service.NewMockSmfAppInterface(gomock.NewController(t))
	consumer, err := consumer.NewConsumer(mockSmf)
	require.NoError(t, err)

	processor, err := processor.NewProcessor(mockSmf)
	require.NoError(t, err)

	service.SMF = mockSmf
	mockSmf.EXPECT().Context().Return(smf_context.GetSelf()).AnyTimes()
	mockSmf.EXPECT().Consumer().Return(consumer).AnyTimes()

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			httpRecorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(httpRecorder)

			request := models.PostSmContextsRequestBody{
				JsonData: &models.Smf_PDUSess_SmContextCreateData{
					Supi:         "imsi-208930000007487",
					Pei:          "imeisv-1110000000000000",
					Gpsi:         "msisdn-0900000000",
					PduSessionId: 10,
					Dnn:          tc.input.dnn,
					SNssai:       tc.input.snssai,
					ServingNfId:  "c8d0ee65-f466-48aa-a42f-235ec771cb52",
					Guami: &models.Guami{
						PlmnId: &models.PlmnIdNid{
							Mcc: "208",
							Mnc: "93",
						},
						AmfId: "cafe00",
					},
					AnType: "3GPP_ACCESS",
					ServingNetwork: &models.PlmnIdNid{
						Mcc: "208",
						Mnc: "93",
					},
				},
				BinaryDataN1SmMessage: &multipart.RelatedContent{
					ContentID: "GSM_NAS", Content: buildPDUSessionEstablishmentRequest(10, tc.input.pti, nasie.PDUSessType_IPv4),
				},
			}

			processor.HandlePDUSessionSMContextCreate(c, request, nil)

			httpResp := httpRecorder.Result()
			defer func() {
				errClose := httpResp.Body.Close()
				require.NoError(t, errClose)
			}()

			rawBytes, errReadAll := io.ReadAll(httpResp.Body)
			require.NoError(t, errReadAll)

			actual := models.PostSmContextsResponse403{}
			err = openapi.Deserialize(&actual, rawBytes, httpResp.Header.Get("Content-Type"))
			require.NoError(t, err)

			require.Equal(t, http.StatusForbidden, httpResp.StatusCode)
			require.NotNil(t, actual.JsonData)
			require.NotNil(t, actual.JsonData.Error)
			require.Equal(t, PDUSession_errors.DnnNotSupported.Cause, actual.JsonData.Error.Cause)
			require.Equal(t, PDUSession_errors.DnnNotSupported.Status, actual.JsonData.Error.Status)
			require.NotNil(t, actual.BinaryDataN1SmMessage)
			require.Equal(t,
				buildPDUSessionEstablishmentReject(10, 0, nasie.Cause5GSM_ReqRejected),
				actual.BinaryDataN1SmMessage.Content,
			)
		})
	}
}

func TestHandlePDUSessionSMContextCreate_TokenCtxFailureReleasesSMContext(t *testing.T) {
	openapi.InterceptInnerHttp2Client(t, false)
	initConfig()
	initStubPFCP()

	allUPFs := smf_context.GetSelf().UserPlaneInformation.UPFs
	for _, upfNode := range allUPFs {
		upfNode.UPF.EstablishAssociation(context.Background())
	}

	const (
		supi   = "imsi-208930000001176"
		pduSID = 11
		nrfURI = "http://127.0.0.11:8000"
	)

	smfSelf := smf_context.GetSelf()
	origOAuth2Required, origNrfURI := smfSelf.OAuth2Required, smfSelf.NrfUri
	smfSelf.OAuth2Required = true
	smfSelf.NrfUri = nrfURI
	t.Cleanup(func() {
		smfSelf.OAuth2Required = origOAuth2Required
		smfSelf.NrfUri = origNrfURI
	})

	// NRF refuses to issue the access token needed for the UDM SDM request.
	gock.New(nrfURI).
		Post("/oauth2/token").
		Persist().
		Reply(http.StatusInternalServerError)

	mockSmf := service.NewMockSmfAppInterface(gomock.NewController(t))
	consumer, err := consumer.NewConsumer(mockSmf)
	require.NoError(t, err)

	processor, err := processor.NewProcessor(mockSmf)
	require.NoError(t, err)

	service.SMF = mockSmf
	mockSmf.EXPECT().Context().Return(smfSelf).AnyTimes()
	mockSmf.EXPECT().Consumer().Return(consumer).AnyTimes()

	httpRecorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(httpRecorder)

	request := models.PostSmContextsRequestBody{
		JsonData: &models.Smf_PDUSess_SmContextCreateData{
			Supi:         supi,
			Pei:          "imeisv-1110000000000000",
			Gpsi:         "msisdn-0900000000",
			PduSessionId: pduSID,
			Dnn:          "internet",
			SNssai: &models.Snssai{
				Sst: 1,
				Sd:  "112232",
			},
			ServingNfId: "c8d0ee65-f466-48aa-a42f-235ec771cb52",
			Guami: &models.Guami{
				PlmnId: &models.PlmnIdNid{
					Mcc: "208",
					Mnc: "93",
				},
				AmfId: "cafe00",
			},
			AnType: "3GPP_ACCESS",
			ServingNetwork: &models.PlmnIdNid{
				Mcc: "208",
				Mnc: "93",
			},
		},
		BinaryDataN1SmMessage: &multipart.RelatedContent{
			ContentID: "GSM_NAS", Content: buildPDUSessionEstablishmentRequest(pduSID, 1, nasie.PDUSessType_IPv4),
		},
	}

	processor.HandlePDUSessionSMContextCreate(c, request, nil)

	httpResp := httpRecorder.Result()
	defer func() {
		require.NoError(t, httpResp.Body.Close())
	}()

	rawBytes, err := io.ReadAll(httpResp.Body)
	require.NoError(t, err)

	require.Equal(t, http.StatusGatewayTimeout, httpResp.StatusCode)

	actual := models.PostSmContextsResponse403{}
	err = openapi.Deserialize(&actual, rawBytes, httpResp.Header.Get("Content-Type"))
	require.NoError(t, err)
	require.NotNil(t, actual.JsonData)
	require.NotNil(t, actual.JsonData.Error)
	require.Equal(t, PDUSession_errors.NetworkFailure.Cause, actual.JsonData.Error.Cause)
	require.NotNil(t, actual.BinaryDataN1SmMessage)
	require.Equal(t,
		buildPDUSessionEstablishmentReject(pduSID, 1, nasie.Cause5GSM_NwFailure),
		actual.BinaryDataN1SmMessage.Content,
	)

	// The SM context must not be left behind in the pool.
	require.Eventually(t, func() bool {
		return smf_context.GetSMContextById(supi, pduSID) == nil
	}, time.Second, 10*time.Millisecond)
}

// TS 23.503 6.2.2.1 and TS 29.512 4.2.4.15: an initial PCC installation
// failure leaves no active rule. Report it before terminating the association.
func TestCreateSMContextRejectsPccRuleFailure(t *testing.T) {
	const psi, pti = 10, 7
	for _, status := range []int{http.StatusOK, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			p := setupCreateTest(t, &acceptTestPFCPClient{})
			stubSMPolicyCreate(map[string]*models.Pcf_SMPolCtrl_PccRule{
				"missing-flow": {PccRuleId: "missing-flow"},
			})
			report := gock.New("http://127.0.0.7:8000" + factory.PcfSmpolicycontrolUriPrefix).
				Post("/sm-policies/" + acceptTestSupi + "-10/update").
				JSON(models.Pcf_SMPolCtrl_SmPolicyUpdateContextData{
					RuleReports: []models.Pcf_SMPolCtrl_RuleReport{{
						PccRuleIds:  []string{"missing-flow"},
						RuleStatus:  models.Pcf_SMPolCtrl_RuleStatus_INACTIVE,
						FailureCode: models.Pcf_SMPolCtrl_FailureCode_MISS_FLOW_INFO,
					}},
				}).Reply(status).JSON(struct{}{})
			var sm *smf_context.SMContext
			policyDelete := stubSMPolicyDelete().Map(func(r *http.Response) *http.Response {
				require.True(t, report.Done(), "policy deleted before reporting the failed PCC rule")
				sm = smf_context.GetSMContextById(acceptTestSupi, psi)
				return r
			})

			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			plmn := &models.PlmnIdNid{Mcc: "208", Mnc: "93"}
			p.HandlePDUSessionSMContextCreate(c, models.PostSmContextsRequestBody{
				JsonData: &models.Smf_PDUSess_SmContextCreateData{
					Supi: acceptTestSupi, PduSessionId: psi, Dnn: "internet",
					SNssai: testConfig.Configuration.SNssaiInfo[0].SNssai,
					Guami:  &models.Guami{PlmnId: plmn}, ServingNetwork: plmn,
					AnType: models.AccessType_3_GPP_ACCESS,
				},
				BinaryDataN1SmMessage: &multipart.RelatedContent{
					Content: buildPDUSessionEstablishmentRequest(psi, pti, nasie.PDUSessType_IPv4),
				},
			}, nil)

			require.Equal(t, http.StatusGatewayTimeout, rec.Code)
			require.Empty(t, rec.Header().Get("Location"))
			var rsp models.PostSmContextsResponse504
			require.NoError(t, openapi.Deserialize(&rsp, rec.Body.Bytes(), rec.Header().Get("Content-Type")))
			require.NotNil(t, rsp.JsonData)
			require.NotNil(t, rsp.JsonData.Error)
			require.Equal(t, "NETWORK_FAILURE", rsp.JsonData.Error.Cause)
			require.NotNil(t, rsp.JsonData.N1SmMsg)
			require.NotNil(t, rsp.BinaryDataN1SmMessage)
			require.Equal(t, buildPDUSessionEstablishmentReject(psi, pti, nasie.Cause5GSM_NwFailure),
				rsp.BinaryDataN1SmMessage.Content)
			require.Equal(t, rsp.BinaryDataN1SmMessage.ContentID, rsp.JsonData.N1SmMsg.ContentId)
			require.True(t, policyDelete.Done())
			require.NotNil(t, sm)
			waitForSMContextRelease(t, sm)
			require.Empty(t, sm.Tunnel.DataPathPool)
			require.Empty(t, sm.PFCPContext)
		})
	}
}

func stubChargingCreate(t *testing.T, status int, location string, body any) *gock.Response {
	t.Helper()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if location != "" {
			w.Header().Set("Location", "http://"+r.Host+r.URL.Path+location)
		}
		w.Header().Set("Content-Type", "application/json")
		if _, ok := body.(models.ProblemDetails); ok {
			w.Header().Set("Content-Type", "application/problem+json")
		}
		w.WriteHeader(status)
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Errorf("write CHF response: %v", err)
		}
	}))
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	t.Cleanup(server.Close)
	addr := server.Listener.Addr().(*net.TCPAddr)

	gock.New("http://127.0.0.10:8000"+factory.NrfDiscUriPrefix).
		Get("/nf-instances").
		MatchParam("target-nf-type", "CHF").
		MatchParam("requester-nf-type", "SMF").
		Reply(http.StatusOK).
		JSON(models.Nrf_NFDisc_SearchResult{NfInstances: []models.Nrf_NFDisc_NFProfile{{
			NfInstanceId: "test-chf", NfType: "CHF", NfStatus: "REGISTERED",
			NfServices: []models.Nrf_NFDisc_NFService{{
				ServiceName: "nchf-convergedcharging", Scheme: "http", NfServiceStatus: "REGISTERED",
				IpEndPoints: []models.Nrf_NFMgmt_IpEndPoint{{Ipv4Address: addr.IP.String(), Port: int32(addr.Port)}},
			}},
		}}})
	return gock.New(server.URL).Post("/nchf-convergedcharging/v3/chargingdata$").EnableNetworking().Reply(0)
}

func TestCreateSMContextChargingFailure(t *testing.T) {
	const psi = 10
	first := models.Chf_ConvCharging_ChargingDataResponse{InvocationSequenceNumber: 1}
	for _, tc := range []struct {
		name     string
		status   int
		location string
		body     any
		denied   bool
	}{
		{"server failure", 500, "", models.ProblemDetails{Cause: "SYSTEM_FAILURE"}, false},
		{"unknown user", 404, "", models.ProblemDetails{Cause: "USER_UNKNOWN"}, true},
		{"quota denied", 403, "", models.ProblemDetails{Cause: "QUOTA_LIMIT_REACHED"}, true},
		{"no location", 201, "", first, false},
		{"empty reference", 201, "/", first, false},
		{"collection only", 201, "?id=1", first, false},
		{"extra path segment", 201, "/ref/update", first, false},
		{"wrong sequence", 201, "/ref", models.Chf_ConvCharging_ChargingDataResponse{InvocationSequenceNumber: 2}, false},
		{"failed invocation", 201, "/ref", models.Chf_ConvCharging_ChargingDataResponse{
			InvocationSequenceNumber: 1, InvocationResult: &models.Chf_ConvCharging_InvocationResult{
				Error: &models.ProblemDetails{Cause: "CHARGING_FAILED"},
			},
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := setupAcceptTest(t, &acceptTestPFCPClient{})
			create := stubChargingCreate(t, tc.status, tc.location, tc.body)
			var sm *smf_context.SMContext
			policyDelete := stubSMPolicyDelete().Map(func(r *http.Response) *http.Response {
				sm = smf_context.GetSMContextById(acceptTestSupi, psi)
				return r
			})
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			p.HandlePDUSessionSMContextCreate(c, acceptTestCreateRequest(psi), nil)
			require.True(t, create.Done())
			want, cause := PDUSession_errors.NetworkFailure, nasie.Cause5GSM_NwFailure
			if tc.denied {
				want, cause = PDUSession_errors.SubscriptionDenied, nasie.Cause5GSM_ReqRejected
			}
			require.Equal(t, int(want.Status), rec.Code)
			require.Empty(t, rec.Header().Get("Location"))
			var rsp models.PostSmContextsResponse403
			require.NoError(t, openapi.Deserialize(&rsp, rec.Body.Bytes(), rec.Header().Get("Content-Type")))
			require.NotNil(t, rsp.JsonData)
			require.NotNil(t, rsp.JsonData.Error)
			require.Equal(t, want.Cause, rsp.JsonData.Error.Cause)
			require.NotNil(t, rsp.BinaryDataN1SmMessage)
			require.Equal(t, buildPDUSessionEstablishmentReject(psi, psi, cause), rsp.BinaryDataN1SmMessage.Content)
			require.True(t, policyDelete.Done())
			require.NotNil(t, sm)
			waitForSMContextRelease(t, sm)
			require.Empty(t, sm.ChargingDataRef)
			require.Empty(t, sm.SessionRules)
			require.Empty(t, sm.PFCPContext)
		})
	}
}

func TestCreateSMContextChargingAccepted(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		location string
		body     any
		wantRef  string
	}{
		{"charged", 201, "/ref-1", models.Chf_ConvCharging_ChargingDataResponse{InvocationSequenceNumber: 1}, "ref-1"},
		{"exempt", 403, "", models.ProblemDetails{Cause: "CHARGING_NOT_APPLICABLE"}, ""},
		{"exempt invocation", 403, "", models.Chf_ConvCharging_ChargingDataResponse{
			InvocationResult: &models.Chf_ConvCharging_InvocationResult{
				Error: &models.ProblemDetails{Cause: "CHARGING_NOT_APPLICABLE"},
			},
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := setupAcceptTest(t, &acceptTestPFCPClient{})
			create := stubChargingCreate(t, tc.status, tc.location, tc.body)
			stubN1N2MessageTransfer(models.Amf_Comm_N1N2MessageTransferCause_N1_N2_TRANSFER_INITIATED)
			sm := createAcceptTestSMContext(t, p, 11, nil)
			sm.SMLock.Lock()
			defer sm.SMLock.Unlock()
			require.True(t, create.Done())
			require.Equal(t, smf_context.Active, sm.State())
			require.Equal(t, tc.wantRef, sm.ChargingDataRef)
		})
	}
}
