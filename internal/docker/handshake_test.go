package docker

import (
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

type deadlineFailConn struct{ net.Conn }

func (deadlineFailConn) SetDeadline(time.Time) error { return errors.New("deadline refused") }

func TestUpgradeHandshakeStages(t *testing.T) {
	t.Run("deadline failure", func(t *testing.T) {
		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()
		resp, _, err := UpgradeHandshake(deadlineFailConn{a}, time.Now().Add(time.Second), func(io.Writer) error { return nil }, nil)
		if resp != nil {
			resp.Body.Close()
			t.Fatalf("resp = %v, want nil", resp)
		}
		var hs *HandshakeError
		if !errors.As(err, &hs) || hs.Stage != HandshakeStageDeadline {
			t.Fatalf("err = %v, want deadline stage", err)
		}
		if err.Error() != "deadline refused" || errors.Unwrap(err) == nil {
			t.Fatalf("error text/unwrap wrong: %v", err)
		}
	})

	t.Run("write failure", func(t *testing.T) {
		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()
		resp, _, err := UpgradeHandshake(a, time.Now().Add(time.Second), func(io.Writer) error { return errors.New("boom") }, nil)
		if resp != nil {
			resp.Body.Close()
			t.Fatalf("resp = %v, want nil", resp)
		}
		var hs *HandshakeError
		if !errors.As(err, &hs) || hs.Stage != HandshakeStageWrite {
			t.Fatalf("err = %v, want write stage", err)
		}
	})

	t.Run("read failure on silent peer", func(t *testing.T) {
		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()
		resp, _, err := UpgradeHandshake(a, time.Now().Add(50*time.Millisecond), func(io.Writer) error { return nil }, nil)
		if resp != nil {
			resp.Body.Close()
			t.Fatalf("resp = %v, want nil", resp)
		}
		var hs *HandshakeError
		if !errors.As(err, &hs) || hs.Stage != HandshakeStageRead {
			t.Fatalf("err = %v, want read stage", err)
		}
	})

	t.Run("response with buffered leftover", func(t *testing.T) {
		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()
		go func() {
			_, _ = io.WriteString(b, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\nextra")
		}()
		resp, br, err := UpgradeHandshake(a, time.Now().Add(time.Second), func(io.Writer) error { return nil }, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("status = %d", resp.StatusCode)
		}
		buf := make([]byte, 5)
		if _, err := io.ReadFull(br, buf); err != nil || !strings.HasPrefix(string(buf), "extra") {
			t.Fatalf("leftover = %q, %v", buf, err)
		}
	})
}
