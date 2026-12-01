package integrations

import (
	"fmt"
	"net"
)

// SendWOL sends a standard Wake-on-LAN UDP magic packet (6x 0xFF followed by 16x MAC)
// to broadcastAddr (defaults to 255.255.255.255:9).
func SendWOL(macStr, broadcastAddr string) error {
	hw, err := net.ParseMAC(macStr)
	if err != nil {
		return fmt.Errorf("invalid MAC %q: %w", macStr, err)
	}
	if len(hw) != 6 {
		return fmt.Errorf("MAC %q must be 6 bytes", macStr)
	}
	if broadcastAddr == "" {
		broadcastAddr = "255.255.255.255:9"
	}

	var packet [102]byte
	for i := range 6 {
		packet[i] = 0xff
	}
	for i := range 16 {
		copy(packet[6+i*6:], hw)
	}

	raddr, err := net.ResolveUDPAddr("udp4", broadcastAddr)
	if err != nil {
		return fmt.Errorf("resolve broadcast addr: %w", err)
	}
	conn, err := net.DialUDP("udp4", nil, raddr)
	if err != nil {
		return fmt.Errorf("dial udp: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.Write(packet[:]); err != nil {
		return fmt.Errorf("send wol packet: %w", err)
	}
	return nil
}
