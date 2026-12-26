package fetch

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// A connection that went dead without being closed (a router forgot it): the
// next try must use a new one, not wait on the old one again.
func TestDeadConnection(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") }))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var first atomic.Bool // drops everything on the first connection once set
	go func() {
		for n := 0; ; n++ {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				return
			}
			relay := func(to, from net.Conn, old bool) {
				b := make([]byte, 4096)
				for {
					k, err := from.Read(b)
					if err != nil {
						to.Close()
						return
					}
					if !(old && first.Load()) {
						to.Write(b[:k])
					}
				}
			}
			go relay(up, c, n == 0)
			go relay(c, up, n == 0)
		}
	}()

	old, pause := Client, Pause
	defer func() { Client, Pause = old, pause }()
	Pause = time.Millisecond
	tr := old.Transport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	tr.ResponseHeaderTimeout = 300 * time.Millisecond
	if tr.HTTP2 != nil {
		tr.HTTP2.SendPingTimeout, tr.HTTP2.PingTimeout = 100*time.Millisecond, 100*time.Millisecond
	}
	Client = &http.Client{Transport: tr}

	url := "https://" + ln.Addr().String() + "/x"
	if _, err := Bytes(url, 10); err != nil {
		t.Fatal(err)
	}
	first.Store(true)
	if b, err := Bytes(url, 10); err != nil || string(b) != "ok" {
		t.Errorf("after the connection died: %q, %v", b, err)
	}
}
