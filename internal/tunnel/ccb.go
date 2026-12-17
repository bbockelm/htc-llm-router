package tunnel

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/htcondor/cedar/addresses"
	"github.com/htcondor/cedar/ccb"
	"github.com/htcondor/cedar/security"
)

// noReturnAddr asks the broker to relay: neither end can accept a connection.
// Nothing dials it.
const noReturnAddr = "<0.0.0.0:0>"

// dialCCB reaches the router through any of its brokers.
func dialCCB(ctx context.Context, contacts []string, token string) (net.Conn, error) {
	var cs []addresses.CCBContact
	for _, s := range contacts {
		addr, id, ok := addresses.SplitCCBContact(s)
		if !ok {
			return nil, fmt.Errorf("bad CCB contact %q", s)
		}
		cs = append(cs, addresses.CCBContact{BrokerAddr: addr, CCBID: id, Raw: s})
	}
	sec := &security.SecurityConfig{
		AuthMethods:    []security.AuthMethod{security.AuthNone},
		Authentication: security.SecurityOptional,
		CryptoMethods:  []security.CryptoMethod{security.CryptoAES},
		Encryption:     security.SecurityOptional,
		Integrity:      security.SecurityOptional,
	}
	if token != "" {
		sec.AuthMethods = []security.AuthMethod{security.AuthToken}
		sec.Authentication = security.SecurityRequired
		sec.Token = token
	}
	return ccb.Dial(ctx, cs, ccb.DialOptions{
		Security: sec, ProxyReturnAddr: noReturnAddr, RequireStreaming: true,
		TargetDesc: serverName, Timeout: helloTimeout,
	})
}

// CCBListener receives workers through HTCondor connection brokers.
type CCBListener struct{ l *ccb.Listener }

// ListenCCB registers the server with brokers. sec must be good for
// CCB_REGISTER, which needs DAEMON authorization at the broker.
func (s *Server) ListenCCB(ctx context.Context, brokers []string, name string, sec *security.SecurityConfig) *CCBListener {
	return &CCBListener{ccb.NewListener(ccb.ListenerConfig{
		BrokerAddrs: brokers, Security: sec, Name: name,
		HeartbeatInterval: 5 * time.Minute, ReconnectInterval: 15 * time.Second,
		Handler: func(c net.Conn, _ ccb.InboundMeta) { s.ServeConn(ctx, c, "ccb") },
	})}
}

// Run keeps the registrations up until ctx ends.
func (c *CCBListener) Run(ctx context.Context) error { return c.l.Run(ctx) }

// Contacts are the addresses workers use; empty until a broker has answered.
func (c *CCBListener) Contacts() []string { return c.l.Contacts() }
