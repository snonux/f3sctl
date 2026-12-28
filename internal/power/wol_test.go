package power

import (
	"bytes"
	"errors"
	"net"
	"testing"
	"time"

	"git.buetow.org/f3sctl/internal/config"
	"git.buetow.org/f3sctl/internal/inventory"
)

func TestWakeSendsMagicPacket(t *testing.T) {
	cfg := config.Default()
	cfg.Inventory.Broadcast = "127.0.0.1"
	h := inventory.Host{Name: "test", MAC: "02:01:23:45:67:89"}
	receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(cfg.Inventory.Broadcast)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = receiver.Close() }()

	// Check the production destination before redirecting to the
	// ephemeral port. Both cases exercise the real UDP write.
	wake := func(t *testing.T, closeBeforeWrite bool) error {
		t.Helper()
		e, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		e.dialUDP = func(network string, local, remote *net.UDPAddr) (*net.UDPConn, error) {
			if network != "udp4" || remote.String() != "127.0.0.1:9" {
				t.Fatalf("dial %s %s, want udp4 127.0.0.1:9", network, remote)
			}
			conn, err := net.DialUDP(network, local, receiver.LocalAddr().(*net.UDPAddr))
			if err != nil {
				t.Fatal(err)
			}
			if closeBeforeWrite {
				if err := conn.Close(); err != nil {
					t.Fatal(err)
				}
			}
			return conn, nil
		}
		return e.powerBackend().Wake(h)
	}

	t.Run("send", func(t *testing.T) {
		if err := wake(t, false); err != nil {
			t.Fatal(err)
		}
		if err := receiver.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		mac := []byte{0x02, 0x01, 0x23, 0x45, 0x67, 0x89}
		want := append(bytes.Repeat([]byte{0xff}, 6), bytes.Repeat(mac, 16)...)
		got := make([]byte, len(want)+1) // detect a trailing byte too
		n, err := receiver.Read(got)
		if err != nil {
			t.Fatalf("reading magic packet: %v", err)
		}
		if !bytes.Equal(got[:n], want) {
			t.Errorf("packet = %x, want %x", got[:n], want)
		}
	})

	t.Run("write error", func(t *testing.T) {
		if err := wake(t, true); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Wake error = %v, want wrapped net.ErrClosed", err)
		}
	})
}

// TestMagicPacket checks the wire format: six 0xFF bytes then the MAC sixteen
// times. This is worth pinning because a malformed packet fails silently --
// the NIC simply ignores it, and the only symptom is a host that does not wake.
func TestMagicPacket(t *testing.T) {
	pkt, err := magicPacket("e8:ff:1e:d7:1c:ac")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(pkt) != 102 {
		t.Fatalf("packet is %d bytes, want 102 (6 sync + 16*6 MAC)", len(pkt))
	}

	if !bytes.Equal(pkt[:6], []byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}) {
		t.Errorf("packet does not start with the 6-byte sync stream: %x", pkt[:6])
	}

	mac := []byte{0xe8, 0xff, 0x1e, 0xd7, 0x1c, 0xac}
	for i := 0; i < 16; i++ {
		off := 6 + i*6
		if !bytes.Equal(pkt[off:off+6], mac) {
			t.Fatalf("repetition %d is %x, want %x", i, pkt[off:off+6], mac)
		}
	}
}

// TestMagicPacketRejectsBadMAC checks that a typo in the inventory is caught
// rather than producing a packet no NIC will match.
func TestMagicPacketRejectsBadMAC(t *testing.T) {
	for _, bad := range []string{"", "not-a-mac", "e8:ff:1e:d7:1c", "XX:XX:XX:XX:XX:XX"} {
		if _, err := magicPacket(bad); err == nil {
			t.Errorf("MAC %q was accepted", bad)
		}
	}
}

// TestMagicPacketRejectsEUI64 guards against a 20-octet InfiniBand-style
// address slipping through: net.ParseMAC accepts EUI-64, but Wake-on-LAN is
// defined only for EUI-48.
func TestMagicPacketRejectsEUI64(t *testing.T) {
	if _, err := magicPacket("00:00:5e:00:53:00:00:01"); err == nil {
		t.Error("an EUI-64 address was accepted; Wake-on-LAN needs a 6-byte MAC")
	}
}
