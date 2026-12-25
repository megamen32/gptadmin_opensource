package main_test

import (
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// lateDNS answers "no such name" to the first misses and an address after that.
func lateDNS(t *testing.T, misses int32) (addr string, asked *atomic.Int32) {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	asked = &atomic.Int32{}
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			end := 12
			for end < n && buf[end] != 0 {
				end += int(buf[end]) + 1
			}
			end += 5 // root label, type, class
			if end > n {
				continue
			}
			reply := append([]byte{}, buf[:end]...)
			reply[2], reply[3] = 0x81, 0x80
			copy(reply[6:12], make([]byte, 6))
			isA := buf[end-3] == 1
			switch {
			case isA && asked.Add(1) <= misses:
				reply[3] = 0x83
			case isA:
				reply[7] = 1
				reply = append(reply, 0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 192, 0, 2, 1)
			case asked.Load() < misses:
				reply[3] = 0x83
			}
			_, _ = conn.WriteTo(reply, from)
		}
	}()
	return conn.LocalAddr().String(), asked
}

// The address of a new free tunnel exists a few seconds before its name does.
// Whoever opens it too early gets "no such host", and the resolver on the way
// may remember that answer for half an hour.
func TestTheAddressIsReturnedOnceItCanBeOpened(t *testing.T) {
	home := t.TempDir()
	fakeAdapter(t, home, "cloudflared", `echo "INF |  https://calm-river-one.trycloudflare.com  |" >&2
sleep 1
touch "$HOME/registered"
echo "INF Registered tunnel connection connIndex=0" >&2`)
	dns, asked := lateDNS(t, 2)
	c := startMCP(t, []string{"HOME=" + home, "PATH=/usr/bin:/bin", "BEZHOOK_BACKEND=cloudflared", "BEZHOOK_DNS=" + dns})
	if result, failed := c.expose(map[string]any{"action": "create", "port": 3000, "private": false}); failed {
		t.Fatalf("create: %v", result)
	}
	if _, err := os.Stat(filepath.Join(home, "registered")); err != nil {
		t.Error("the address was returned before the tunnel was connected")
	}
	if asked.Load() < 3 {
		t.Errorf("the address was returned before its name existed (%d lookups)", asked.Load())
	}
}

func TestABlockedResolverDoesNotHoldTheLink(t *testing.T) {
	home := t.TempDir()
	fakeAdapter(t, home, "cloudflared", fakeCloudflared)
	c := startMCP(t, []string{"HOME=" + home, "PATH=/usr/bin:/bin", "BEZHOOK_BACKEND=cloudflared", "BEZHOOK_DNS=127.0.0.1:1"})
	if result, failed := c.expose(map[string]any{"action": "create", "port": 3000, "private": false}); failed {
		t.Fatalf("create: %v", result)
	}
}
