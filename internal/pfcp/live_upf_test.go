package pfcp

import (
	"context"
	"fmt"
	"net"
	"os"
	"testing"
	"time"

	"github.com/wmnsk/go-pfcp/message"
)

func TestLiveUPFUnexpectedResponse(t *testing.T) {
	target := os.Getenv("PFCP_LIVE_UPF")
	if target == "" {
		t.Skip("set PFCP_LIVE_UPF")
	}
	upf, err := net.ResolveUDPAddr("udp", target)
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.2"), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	s, _ := startTestPfcpServer(t)
	s.retransTimeout = time.Second
	s.maxRetrans = 2
	done := make(chan error, 1)
	go func() {
		buf := make([]byte, 4096)
		proxy.SetReadDeadline(time.Now().Add(4 * time.Second))
		n, smfAddr, err := proxy.ReadFromUDP(buf)
		if err != nil {
			done <- err
			return
		}
		request, err := message.Parse(buf[:n])
		if err != nil {
			done <- err
			return
		}
		if _, ok := request.(*message.HeartbeatRequest); !ok {
			done <- fmt.Errorf("request %T", request)
			return
		}
		if _, err = proxy.WriteToUDP(buf[:n], upf); err != nil {
			done <- err
			return
		}
		n, from, err := proxy.ReadFromUDP(buf)
		if err != nil {
			done <- err
			return
		}
		if !from.IP.Equal(upf.IP) {
			done <- fmt.Errorf("response from %v", from)
			return
		}
		real, err := message.Parse(buf[:n])
		if err != nil {
			done <- err
			return
		}
		if _, ok := real.(*message.HeartbeatResponse); !ok || real.Sequence() != request.Sequence() {
			done <- fmt.Errorf("UPF response %T sequence %d", real, real.Sequence())
			return
		}
		actual := append([]byte(nil), buf[:n]...)
		wrong := message.NewAssociationUpdateResponse(request.Sequence())
		packet, err := wrong.Marshal()
		if err != nil {
			done <- err
			return
		}
		if _, err = proxy.WriteToUDP(packet, smfAddr); err != nil {
			done <- err
			return
		}
		time.Sleep(100 * time.Millisecond)
		_, err = proxy.WriteToUDP(actual, smfAddr)
		done <- err
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	response, err := s.SendHeartbeatRequest(ctx, proxy.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatalf("SMF rejected genuine UPF response: %v", err)
	}
	if response == nil {
		t.Fatal("nil UPF response")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	t.Logf("PASS genuine UPF Heartbeat Response seq=%d after injected wrong response", response.Sequence())
}
