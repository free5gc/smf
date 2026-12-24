package context

import (
	"context"
	"fmt"
	"math"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/free5gc/openapi/models"
	"github.com/free5gc/openapi/oauth"
	"github.com/free5gc/smf/internal/logger"
	"github.com/free5gc/smf/internal/pfcp/pfcptype"
	"github.com/free5gc/smf/pkg/factory"
	"github.com/free5gc/util/idgenerator"
)

func Init(config *factory.Config) {
	smfContext.NfInstanceID = config.GetNfInstanceId()
}

type NFContext interface {
	OAuth2Enabled() bool
	AuthorizationCheck(token string, serviceName models.Nrf_NFMgmt_ServiceName) error
}

var _ NFContext = &SMFContext{}

var smfContext SMFContext

type SMFContext struct {
	Name         string
	NfInstanceID string

	URIScheme    models.UriScheme
	BindingIPv4  string
	RegisterIPv4 string
	SBIPort      int

	// N4 interface-related
	CPNodeID     pfcptype.NodeID
	ExternalAddr string
	ListenAddr   string

	UDMProfile models.Nrf_NFDisc_NFProfile
	NfProfile  NFProfile

	Key    string
	PEM    string
	KeyLog string

	SnssaiInfos []*SnssaiSmfInfo

	NrfUri                 string
	NrfCertPem             string
	NrfNfInstanceID        string
	Locality               string
	AssocFailAlertInterval time.Duration
	AssocFailRetryInterval time.Duration
	OAuth2Required         bool

	UserPlaneInformation  *UserPlaneInformation
	PfcpContext           context.Context
	PfcpCancelFunc        context.CancelFunc
	PfcpHeartbeatInterval time.Duration

	// Now only "IPv4" supported
	// TODO: support "IPv6", "IPv4v6", "Ethernet"
	SupportedPDUSessionType string

	// *** For ULCL *** //
	ULCLSupport         bool
	ULCLGroups          map[string][]string
	UEPreConfigPathPool map[string]*UEPreConfigPaths
	UEDefaultPathPool   map[string]*UEDefaultPaths
	LocalSEIDCount      uint64

	// Each pdu session should have a unique charging id
	ChargingIDGenerator *idgenerator.IDGenerator

	Ues *Ues
}

func GenerateChargingID() int32 {
	if smfContext.ChargingIDGenerator != nil {
		if id, err := smfContext.ChargingIDGenerator.Allocate(); err == nil {
			return int32(id)
		}
	}
	return 0
}

func ResolveIP(host string) net.IP {
	if addr, err := net.ResolveIPAddr("ip", host); err != nil {
		return nil
	} else {
		return addr.IP
	}
}

func (s *SMFContext) ExternalIP() net.IP {
	return ResolveIP(s.ExternalAddr)
}

func (s *SMFContext) ListenIP() net.IP {
	return ResolveIP(s.ListenAddr)
}

// RetrieveDnnInformation gets the corresponding dnn info from S-NSSAI and DNN
func RetrieveDnnInformation(snssai *models.Snssai, dnn string) *SnssaiSmfDnnInfo {
	if snssai == nil || dnn == "" {
		return nil
	}
	for _, snssaiInfo := range GetSelf().SnssaiInfos {
		if snssaiInfo.Snssai.EqualModelsSnssai(snssai) {
			return snssaiInfo.DnnInfos[dnn]
		}
	}
	return nil
}

func AllocateLocalSEID() uint64 {
	return atomic.AddUint64(&smfContext.LocalSEIDCount, 1)
}

func InitSmfContext(config *factory.Config) error {
	if config == nil {
		return fmt.Errorf("config is nil")
	}

	logger.CtxLog.Infof("smfconfig Info: Version[%s] Description[%s]", config.Info.Version, config.Info.Description)
	configuration := config.Configuration
	if configuration.SmfName != "" {
		smfContext.Name = configuration.SmfName
	}

	sbi := configuration.Sbi
	if sbi == nil {
		return fmt.Errorf("configuration needs \"sbi\" value")
	} else {
		smfContext.URIScheme = models.UriScheme(sbi.Scheme)
		smfContext.RegisterIPv4 = factory.SmfSbiDefaultIPv4 // default localhost
		smfContext.SBIPort = factory.SmfSbiDefaultPort      // default port
		if sbi.RegisterIPv4 != "" {
			smfContext.RegisterIPv4 = sbi.RegisterIPv4
		}
		if sbi.Port != 0 {
			smfContext.SBIPort = sbi.Port
		}

		if tls := sbi.Tls; tls != nil {
			smfContext.Key = tls.Key
			smfContext.PEM = tls.Pem
		}

		smfContext.BindingIPv4 = os.Getenv(sbi.BindingIPv4)
		if smfContext.BindingIPv4 != "" {
			logger.CtxLog.Info("Parsing ServerIPv4 address from ENV Variable.")
		} else {
			smfContext.BindingIPv4 = sbi.BindingIPv4
			if smfContext.BindingIPv4 == "" {
				logger.CtxLog.Warn("Error parsing ServerIPv4 address as string. Using the 0.0.0.0 address as default.")
				smfContext.BindingIPv4 = "0.0.0.0"
			}
		}
	}

	if configuration.NrfUri != "" {
		smfContext.NrfUri = configuration.NrfUri
	} else {
		logger.CtxLog.Warn("NRF Uri is empty! Using localhost as NRF IPv4 address.")
		smfContext.NrfUri = fmt.Sprintf("%s://%s:%d", smfContext.URIScheme, "127.0.0.1", 29510)
	}
	smfContext.NrfCertPem = configuration.NrfCertPem

	if pfcp := configuration.PFCP; pfcp != nil {
		smfContext.ListenAddr = pfcp.ListenAddr
		smfContext.ExternalAddr = pfcp.ExternalAddr

		if ip := net.ParseIP(pfcp.NodeID); ip == nil {
			smfContext.CPNodeID = pfcptype.NodeID{
				NodeIdType: pfcptype.NodeIdTypeFqdn,
				FQDN:       pfcp.NodeID,
			}
		} else {
			ipv4 := ip.To4()
			if ipv4 != nil {
				smfContext.CPNodeID = pfcptype.NodeID{
					NodeIdType: pfcptype.NodeIdTypeIpv4Address,
					IP:         ipv4,
				}
			} else {
				smfContext.CPNodeID = pfcptype.NodeID{
					NodeIdType: pfcptype.NodeIdTypeIpv6Address,
					IP:         ip,
				}
			}
		}

		smfContext.PfcpHeartbeatInterval = pfcp.HeartbeatInterval
		var multipleOfInterval time.Duration = 5
		if pfcp.AssocFailAlertInterval == 0 {
			smfContext.AssocFailAlertInterval = multipleOfInterval * time.Minute
		} else {
			smfContext.AssocFailAlertInterval = pfcp.AssocFailAlertInterval
		}
		if pfcp.AssocFailRetryInterval == 0 {
			smfContext.AssocFailRetryInterval = multipleOfInterval * time.Second
		} else {
			smfContext.AssocFailRetryInterval = pfcp.AssocFailRetryInterval
		}
	}

	smfContext.SnssaiInfos = make([]*SnssaiSmfInfo, 0, len(configuration.SNssaiInfo))

	for _, snssaiInfoConfig := range configuration.SNssaiInfo {
		snssaiInfo := SnssaiSmfInfo{}
		snssaiInfo.Snssai = SNssai{
			Sst: snssaiInfoConfig.SNssai.Sst,
			Sd:  snssaiInfoConfig.SNssai.Sd,
		}

		snssaiInfo.DnnInfos = make(map[string]*SnssaiSmfDnnInfo)

		for _, dnnInfoConfig := range snssaiInfoConfig.DnnInfos {
			dnnInfo := SnssaiSmfDnnInfo{}
			if dnnInfoConfig.DNS != nil {
				dnnInfo.DNS.IPv4Addr = net.ParseIP(dnnInfoConfig.DNS.IPv4Addr).To4()
				dnnInfo.DNS.IPv6Addr = net.ParseIP(dnnInfoConfig.DNS.IPv6Addr).To16()
			}
			if dnnInfoConfig.PCSCF != nil {
				dnnInfo.PCSCF.IPv4Addr = net.ParseIP(dnnInfoConfig.PCSCF.IPv4Addr).To4()
			}
			snssaiInfo.DnnInfos[dnnInfoConfig.Dnn] = &dnnInfo
		}
		smfContext.SnssaiInfos = append(smfContext.SnssaiInfos, &snssaiInfo)
	}

	smfContext.ULCLSupport = configuration.ULCL

	smfContext.SupportedPDUSessionType = "IPv4"

	userPlaneInformation, err := NewUserPlaneInformation(&configuration.UserPlaneInformation)
	if err != nil {
		return fmt.Errorf("initialize user plane information failed: %w", err)
	}
	smfContext.UserPlaneInformation = userPlaneInformation

	smfContext.ChargingIDGenerator = idgenerator.NewGenerator(1, math.MaxUint32)

	smfContext.SetupNFProfile(config)

	smfContext.Locality = configuration.Locality

	TeidGenerator = idgenerator.NewGenerator(1, math.MaxUint32)

	smfContext.Ues = InitSmfUeData()

	return nil
}

func InitSMFUERouting(routingConfig *factory.RoutingConfig) {
	if !smfContext.ULCLSupport {
		return
	}

	if routingConfig == nil {
		logger.CtxLog.Error("configuration needs the routing config")
		return
	}

	logger.CtxLog.Infof("ue routing config Info: Version[%s] Description[%s]",
		routingConfig.Info.Version, routingConfig.Info.Description)

	UERoutingInfo := routingConfig.UERoutingInfo
	smfContext.UEPreConfigPathPool = make(map[string]*UEPreConfigPaths)
	smfContext.UEDefaultPathPool = make(map[string]*UEDefaultPaths)
	smfContext.ULCLGroups = make(map[string][]string)

	for groupName, routingInfo := range UERoutingInfo {
		logger.CtxLog.Debugln("Set context for ULCL group: ", groupName)
		smfContext.ULCLGroups[groupName] = routingInfo.Members
		uePreConfigPaths, err := NewUEPreConfigPaths(routingInfo.SpecificPaths)
		if err != nil {
			logger.CtxLog.Warnln(err)
		} else {
			smfContext.UEPreConfigPathPool[groupName] = uePreConfigPaths
		}
		ueDefaultPaths, err := NewUEDefaultPaths(smfContext.UserPlaneInformation, routingInfo.Topology)
		if err != nil {
			logger.CtxLog.Warnln(err)
		} else {
			smfContext.UEDefaultPathPool[groupName] = ueDefaultPaths
		}
	}
}

func GetSelf() *SMFContext {
	return &smfContext
}

func GetUserPlaneInformation() *UserPlaneInformation {
	return smfContext.UserPlaneInformation
}

func GetUEDefaultPathPool(groupName string) *UEDefaultPaths {
	return smfContext.UEDefaultPathPool[groupName]
}

func (c *SMFContext) GetTokenCtx(serviceName models.Nrf_NFMgmt_ServiceName, targetNF models.Nrf_NFMgmt_NFType) (
	context.Context, *models.ProblemDetails, error,
) {
	if !c.OAuth2Required {
		return context.TODO(), nil, nil
	}
	return oauth.GetTokenCtx(c.tokenRequest(serviceName, targetNF))
}

func (c *SMFContext) GetTokenCtxForNFInstance(serviceName models.Nrf_NFMgmt_ServiceName,
	targetNF models.Nrf_NFMgmt_NFType, targetNFInstanceID string,
) (context.Context, *models.ProblemDetails, error) {
	if !c.OAuth2Required {
		return context.TODO(), nil, nil
	}
	targetID, err := uuid.Parse(strings.TrimSpace(targetNFInstanceID))
	if err != nil {
		return nil, nil, fmt.Errorf("invalid target NF instance ID: %w", err)
	}
	if targetID.Version() != 4 {
		return nil, nil, fmt.Errorf("invalid target NF instance ID: UUID must be version 4")
	}
	return oauth.GetTokenCtx(c.tokenRequestForNFInstance(serviceName, targetNF, targetNFInstanceID))
}

func (c *SMFContext) GetTokenCtxForNRF(serviceName models.Nrf_NFMgmt_ServiceName) (
	context.Context, *models.ProblemDetails, error,
) {
	return c.GetTokenCtxForNFInstance(serviceName, models.Nrf_NFMgmt_NFType_NRF, c.NrfNfInstanceID)
}

func (c *SMFContext) tokenRequest(serviceName models.Nrf_NFMgmt_ServiceName,
	targetNF models.Nrf_NFMgmt_NFType,
) oauth.TokenRequest {
	return oauth.TokenRequest{
		ConsumerNFType: models.Nrf_NFMgmt_NFType_SMF, ConsumerNFInstanceID: c.NfInstanceID,
		TargetNFType: targetNF, NRFURI: c.NrfUri, Scope: string(serviceName),
	}
}

func (c *SMFContext) tokenRequestForNFInstance(serviceName models.Nrf_NFMgmt_ServiceName,
	targetNF models.Nrf_NFMgmt_NFType, targetNFInstanceID string,
) oauth.TokenRequest {
	request := c.tokenRequest(serviceName, targetNF)
	request.TargetNFInstanceID = targetNFInstanceID
	return request
}

func (c *SMFContext) SetOAuth2Required(required bool) error {
	if !required {
		c.OAuth2Required = false
		c.NrfNfInstanceID = ""
		return nil
	}
	if strings.TrimSpace(c.NrfCertPem) == "" {
		return fmt.Errorf("OAuth2 enabled but NRF certificate path is empty")
	}
	if strings.TrimSpace(c.NrfUri) == "" {
		return fmt.Errorf("OAuth2 enabled but NRF URI is empty")
	}
	nrfNfInstanceID, err := oauth.NFInstanceIDFromCertificate(c.NrfCertPem)
	if err != nil {
		return fmt.Errorf("derive trusted NRF instance ID from certificate: %w", err)
	}
	c.NrfNfInstanceID = nrfNfInstanceID
	c.OAuth2Required = true
	return nil
}

func (c *SMFContext) AuthorizationCheck(token string, serviceName models.Nrf_NFMgmt_ServiceName) error {
	if !c.OAuth2Required {
		return nil
	}

	logger.UtilLog.Debugf("SMFContext::AuthorizationCheck: tokenPresent[%t] serviceName[%s]",
		token != "", serviceName)
	return oauth.VerifyOAuth(token, string(serviceName), oauth.AudiencePolicy{
		NFInstanceID: c.NfInstanceID, NFType: models.Nrf_NFMgmt_NFType_SMF,
	}, c.NrfNfInstanceID, c.NrfCertPem)
}

func (c *SMFContext) OAuth2Enabled() bool {
	return c.OAuth2Required
}
