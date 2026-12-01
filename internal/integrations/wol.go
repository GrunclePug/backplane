package integrations

import (
	"errors"
	"fmt"
	"net"
	"strings"
)

// SendWOL sends a standard Wake-on-LAN UDP magic packet (6x 0xFF followed by 16x MAC)
// to any directed broadcast addresses (e.g. "192.0.2.255:9") as well as 255.255.255.255:9.
// Succeeds if at least one destination transmits without error.
func SendWOL(macStr string, broadcastAddrs ...string) error {
	hw, err := net.ParseMAC(strings.TrimSpace(macStr))
	if err != nil {
		return fmt.Errorf("invalid MAC %q: %w", macStr, err)
	}
	if len(hw) != 6 {
		return fmt.Errorf("MAC %q must be 6 bytes", macStr)
	}

	var packet [102]byte
	for i := range 6 {
		packet[i] = 0xff
	}
	for i := range 16 {
		copy(packet[6+i*6:], hw)
	}

	seen := make(map[string]struct{})
	var targets []string
	addTarget := func(addr string) {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			return
		}
		if _, _, err := net.SplitHostPort(addr); err != nil {
			addr = net.JoinHostPort(addr, "9")
		}
		if _, dup := seen[addr]; !dup {
			seen[addr] = struct{}{}
			targets = append(targets, addr)
		}
	}
	for _, a := range broadcastAddrs {
		addTarget(a)
	}
	addTarget("255.255.255.255:9")

	var errs []error
	sent := 0
	for _, target := range targets {
		raddr, err := net.ResolveUDPAddr("udp4", target)
		if err != nil {
			errs = append(errs, fmt.Errorf("resolve %s: %w", target, err))
			continue
		}
		conn, err := net.DialUDP("udp4", nil, raddr)
		if err != nil {
			errs = append(errs, fmt.Errorf("dial %s: %w", target, err))
			continue
		}
		_, werr := conn.Write(packet[:])
		_ = conn.Close()
		if werr != nil {
			errs = append(errs, fmt.Errorf("send to %s: %w", target, werr))
			continue
		}
		sent++
	}
	if sent == 0 {
		return errors.Join(errs...)
	}
	return nil
}
