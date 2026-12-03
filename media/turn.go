package media

import (
	"crypto/tls"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/pion/turn/v4"
)

// turnRelay is one TURN allocation (RFC 8656): a public address on the TURN
// server that forwards packets to and from us.
type turnRelay struct {
	base   net.PacketConn
	client *turn.Client
	conn   net.PacketConn // reads/writes go through the relay
}

func (t *turnRelay) addr() *net.UDPAddr { return t.conn.LocalAddr().(*net.UDPAddr) }

func (t *turnRelay) close() {
	_ = t.conn.Close()
	t.client.Close()
	_ = t.base.Close()
}

// allocateTURN logs in to a TURN server and requests a relay address.
// transport is how we reach the server: UDP (default), TCP or TLS. The
// relayed leg towards the peer is UDP in every case.
func allocateTURN(server, user, pass, transport string) (*turnRelay, error) {
	transport = strings.ToUpper(strings.TrimSpace(transport))
	if _, _, err := net.SplitHostPort(server); err != nil {
		port := "3478"
		if transport == "TLS" {
			port = "5349"
		}
		server = net.JoinHostPort(server, port)
	}
	var base net.PacketConn
	switch transport {
	case "TCP", "TLS":
		var c net.Conn
		var err error
		d := &net.Dialer{Timeout: 5 * time.Second}
		if transport == "TLS" {
			host, _, _ := net.SplitHostPort(server)
			c, err = tls.DialWithDialer(d, "tcp", server, &tls.Config{ServerName: host})
		} else {
			c, err = d.Dial("tcp", server)
		}
		if err != nil {
			return nil, fmt.Errorf("cannot connect over %s: %v", transport, err)
		}
		base = turn.NewSTUNConn(c)
	default:
		c, err := net.ListenPacket("udp4", "0.0.0.0:0")
		if err != nil {
			return nil, err
		}
		base = c
	}
	client, err := turn.NewClient(&turn.ClientConfig{
		STUNServerAddr: server, TURNServerAddr: server,
		Conn: base, Username: user, Password: pass,
		RTO: 300 * time.Millisecond,
	})
	if err != nil {
		_ = base.Close()
		return nil, err
	}
	if err := client.Listen(); err != nil {
		client.Close()
		_ = base.Close()
		return nil, err
	}
	type result struct {
		c   net.PacketConn
		err error
	}
	ch := make(chan result, 1)
	go func() {
		c, err := client.Allocate()
		ch <- result{c, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			client.Close()
			_ = base.Close()
			msg := r.err.Error()
			switch {
			case strings.Contains(msg, "401"), strings.Contains(strings.ToLower(msg), "unauthorized"):
				msg = "the server rejected the username/password"
			case strings.Contains(msg, "timeout"), strings.Contains(msg, "retransmissions"):
				msg = "no reply from the server"
			}
			return nil, fmt.Errorf("%s", msg)
		}
		return &turnRelay{base: base, client: client, conn: r.c}, nil
	case <-time.After(5 * time.Second):
		client.Close()
		_ = base.Close()
		return nil, fmt.Errorf("no reply from the server within 5 s")
	}
}
