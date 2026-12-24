package integrations

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/binary"
	"fmt"
	"maps"
	"math"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

func TestSNMPv3CryptoAndKeyLocalization(t *testing.T) {
	engineID := []byte{0x80, 0x00, 0x1f, 0x88, 0x80, 0xaa, 0xbb, 0xcc, 0xdd}

	for _, auth := range []snmpAuthProto{snmpAuthMD5, snmpAuthSHA1, snmpAuthSHA224, snmpAuthSHA256, snmpAuthSHA384, snmpAuthSHA512} {
		kul, err := localizeSNMPKey(auth, "maplesyrup123", engineID)
		if err != nil || len(kul) == 0 {
			t.Fatalf("localize %s failed: %v", auth, err)
		}
		mac, err := computeSNMPHMAC(auth, kul, []byte("snmpv3 test payload"))
		if err != nil || len(mac) != authMACLen(auth) {
			t.Fatalf("hmac %s failed: len=%d want=%d err=%v", auth, len(mac), authMACLen(auth), err)
		}
	}

	plaintext := []byte("ScopedPDU BER bytes that exceed one AES block cleanly for CFB-128 round-trip testing!")
	for _, priv := range []snmpPrivProto{snmpPrivAES128, snmpPrivAES192, snmpPrivAES256, snmpPrivDES} {
		kul, err := localizeSNMPKey(snmpAuthSHA256, "priv-passphrase-99", engineID)
		if err != nil {
			t.Fatalf("localize priv: %v", err)
		}
		key := extendSNMPPrivKey(snmpAuthSHA256, kul, privKeyLen(priv))
		ct, params, err := encryptSNMPPriv(priv, key, 7, 12345, 0x0102030405060708, plaintext)
		if err != nil {
			t.Fatalf("encrypt %s: %v", priv, err)
		}
		if bytes.Equal(ct, plaintext) {
			t.Fatalf("%s ciphertext matched plaintext", priv)
		}
		pt, err := decryptSNMPPriv(priv, key, 7, 12345, params, ct)
		if err != nil {
			t.Fatalf("decrypt %s: %v", priv, err)
		}
		if !bytes.HasPrefix(pt, plaintext) {
			t.Fatalf("%s decrypted mismatch: got %q", priv, string(pt))
		}
	}
}

type mockSNMPEntry struct {
	oid string
	tlv []byte
}

func startMockSNMPAgent(t *testing.T, community, v3User string, authProto snmpAuthProto, authPass string, privProto snmpPrivProto, privPass string, entries []mockSNMPEntry) (string, func()) {
	t.Helper()
	slices.SortFunc(entries, func(a, b mockSNMPEntry) int { return compareOID(a.oid, b.oid) })

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock snmp udp: %v", err)
	}

	engineID := []byte{0x80, 0x00, 0x1f, 0x88, 0x04, 0x62, 0x70, 0x31}
	const boots int64 = 3
	const engTime int64 = 420

	authKul, _ := localizeSNMPKey(authProto, authPass, engineID)
	privRaw, _ := localizeSNMPKey(authProto, privPass, engineID)
	privKul := extendSNMPPrivKey(authProto, privRaw, privKeyLen(privProto))

	lookupGet := func(oid string) []byte {
		for _, e := range entries {
			if e.oid == oid {
				return e.tlv
			}
		}
		return wrapBERTLV(berTagNoSuchObject, nil)
	}
	lookupNext := func(oid string, maxRep int) []struct {
		oid string
		tlv []byte
	} {
		var out []struct {
			oid string
			tlv []byte
		}
		for _, e := range entries {
			if compareOID(e.oid, oid) > 0 {
				out = append(out, struct {
					oid string
					tlv []byte
				}{e.oid, e.tlv})
				if len(out) >= maxRep {
					break
				}
			}
		}
		if len(out) == 0 {
			out = append(out, struct {
				oid string
				tlv []byte
			}{oid, wrapBERTLV(berTagEndOfMibView, nil)})
		}
		return out
	}

	encodeRespPDU := func(tag byte, reqID int32, items []struct {
		oid string
		tlv []byte
	}) []byte {
		var vbBuf bytes.Buffer
		for _, it := range items {
			var row bytes.Buffer
			row.Write(encodeBEROID(it.oid))
			row.Write(it.tlv)
			vbBuf.Write(wrapBERTLV(berTagSequence, row.Bytes()))
		}
		var body bytes.Buffer
		body.Write(encodeBERInt(int64(reqID)))
		body.Write(encodeBERInt(0))
		body.Write(encodeBERInt(0))
		body.Write(wrapBERTLV(berTagSequence, vbBuf.Bytes()))
		return wrapBERTLV(tag, body.Bytes())
	}

	handlePDU := func(pdu decodedPDU) []byte {
		var out []struct {
			oid string
			tlv []byte
		}
		switch pdu.tag {
		case berTagGetRequest:
			for _, vb := range pdu.varbinds {
				out = append(out, struct {
					oid string
					tlv []byte
				}{vb.OID, lookupGet(vb.OID)})
			}
		case berTagGetNextRequest:
			for _, vb := range pdu.varbinds {
				out = append(out, lookupNext(vb.OID, 1)...)
			}
		case berTagGetBulkRequest:
			maxRep := max(1, int(pdu.errIndex))
			for _, vb := range pdu.varbinds {
				out = append(out, lookupNext(vb.OID, maxRep)...)
			}
		}
		return encodeRespPDU(berTagGetResponse, pdu.requestID, out)
	}

	var salt uint64 = 100
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 65535)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			pkt := append([]byte(nil), buf[:n]...)
			outer, err := readBERTLV(pkt, 0)
			if err != nil || outer.tag != berTagSequence {
				continue
			}
			verTLV, err := readBERTLV(outer.val, 0)
			if err != nil {
				continue
			}
			ver := decodeBERInt(verTLV.val)
			if ver == snmpVer2c {
				comm, pdu, err := decodeSNMPv2cMessage(pkt)
				if err != nil || comm != community {
					continue
				}
				respPDU := handlePDU(pdu)
				var b bytes.Buffer
				b.Write(encodeBERInt(snmpVer2c))
				b.Write(encodeBEROctetString([]byte(community)))
				b.Write(respPDU)
				_, _ = pc.WriteTo(wrapBERTLV(berTagSequence, b.Bytes()), addr)
				continue
			}
			if ver == snmpVer3 {
				// Parse msgID + flags + USM to check discovery vs authenticated request.
				hdrTLV, _ := readBERTLV(outer.val, verTLV.nextOff)
				msgIDTLV, _ := readBERTLV(hdrTLV.val, 0)
				msgID := int32(decodeBERInt(msgIDTLV.val))
				f2, _ := readBERTLV(hdrTLV.val, msgIDTLV.nextOff)
				flagsTLV, _ := readBERTLV(hdrTLV.val, f2.nextOff)
				flags := flagsTLV.val[0]
				secOct, _ := readBERTLV(outer.val, hdrTLV.nextOff)
				usmSeq, _ := readBERTLV(secOct.val, 0)
				engTLV, _ := readBERTLV(usmSeq.val, 0)
				bTLV, _ := readBERTLV(usmSeq.val, engTLV.nextOff)
				tTLV, _ := readBERTLV(usmSeq.val, bTLV.nextOff)
				uTLV, _ := readBERTLV(usmSeq.val, tTLV.nextOff)
				aTLV, _ := readBERTLV(usmSeq.val, uTLV.nextOff)

				// Discovery probe (empty engineID) -> reply with Report PDU containing engineID/boots/time.
				if len(engTLV.val) == 0 {
					repPDU := encodeRespPDU(berTagReport, 0, []struct {
						oid string
						tlv []byte
					}{{snmpUSMUnknownEngineIDOID, wrapBERTLV(berTagCounter32, []byte{1})}})
					scoped := encodeScopedPDU(engineID, "", repPDU)
					usm := encodeUSMParams(engineID, boots, engTime, "", nil, nil)
					resp := encodeSNMPv3Message(msgID, 0x00, usm, scoped, false)
					_, _ = pc.WriteTo(resp, addr)
					continue
				}

				// Verify username + HMAC on authPriv request.
				if string(uTLV.val) != v3User || flags&0x03 != 0x03 {
					continue
				}
				absAuth := outer.valStart + secOct.valStart + usmSeq.valStart + aTLV.valStart
				pktCopy := append([]byte(nil), pkt[:outer.nextOff]...)
				clear(pktCopy[absAuth : absAuth+len(aTLV.val)])
				wantMAC, _ := computeSNMPHMAC(authProto, authKul, pktCopy)
				if !hmac.Equal(aTLV.val, wantMAC) {
					continue
				}

				parsed, err := decodeSNMPv3Message(pkt, authKul, authProto, privKul, privProto)
				if err != nil {
					continue
				}
				respPDU := handlePDU(parsed.pdu)
				scoped := encodeScopedPDU(engineID, "", respPDU)
				salt++
				encData, privParams, err := encryptSNMPPriv(privProto, privKul, uint32(boots), uint32(engTime), salt, scoped)
				if err != nil {
					continue
				}
				macLen := authMACLen(authProto)
				usm := encodeUSMParams(engineID, boots, engTime, v3User, make([]byte, macLen), privParams)
				resp := encodeSNMPv3Message(msgID, 0x03, usm, encData, true)
				respMAC, _ := computeSNMPHMAC(authProto, authKul, resp)
				usmIdx := bytes.Index(resp, usm)
				authOff, _ := findUSMAuthParamOffset(usm)
				copy(resp[usmIdx+authOff:usmIdx+authOff+macLen], respMAC)
				_, _ = pc.WriteTo(resp, addr)
			}
		}
	}()

	return pc.LocalAddr().String(), func() {
		_ = pc.Close()
		<-done
	}
}

func berUintTLV(tag byte, v uint64) []byte {
	var tmp [8]byte
	binary.BigEndian.PutUint64(tmp[:], v)
	i := 0
	for i < 7 && tmp[i] == 0 {
		i++
	}
	raw := tmp[i:]
	if raw[0]&0x80 != 0 {
		raw = append([]byte{0x00}, raw...)
	}
	return wrapBERTLV(tag, raw)
}

// The watts of a UPS once ended up as PoE, which made its rack look like it had a PoE switch.
func TestSNMPUPSLoadIsNotPoE(t *testing.T) {
	addr, stop := startMockSNMPAgent(t, "lab-comm", "snmpadmin", snmpAuthSHA256, "AuthSecret!123", snmpPrivAES128, "PrivSecret!456", []mockSNMPEntry{
		{oidSysDescr, encodeBEROctetString([]byte("Network Management Card"))},
		{oidSysName, encodeBEROctetString([]byte("ups-01"))},
		{oidUPSIdentModel, encodeBEROctetString([]byte("Example UPS 1500"))},
		{oidUPSOutputPower, encodeBERInt(312)},
	})
	defer stop()

	snap, err := newSNMPProvider().Poll(context.Background(), nil, store.Integration{
		ID: 51, SiteID: 1, Kind: "snmp", BaseURL: addr, SiteRef: "v2c", APIKey: "lab-comm",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	d := snap.Devices[0]
	if d.Kind != "snmp_ups" || !d.LoadKnown || d.LoadW != 312 {
		t.Errorf("kind %q, load %.0f W (known: %v), want an snmp_ups with 312 W", d.Kind, d.LoadW, d.LoadKnown)
	}
	if d.PoEWattsKnown || d.PoETotalW != 0 {
		t.Errorf("PoE %.0f W (known: %v), want none", d.PoETotalW, d.PoEWattsKnown)
	}
	if slices.Contains(snap.Capabilities, "poe") {
		t.Errorf("capabilities %v name PoE", snap.Capabilities)
	}
}

func TestSNMPv2cAndSNMPv3AuthPrivPoll(t *testing.T) {
	entries := []mockSNMPEntry{
		{oidSysDescr, encodeBEROctetString([]byte("MikroTik RouterOS 7.18 CRS309-1G-8S+IN Switch"))},
		{oidSysObjectID, encodeBEROID("1.3.6.1.4.1.14988.1")},
		{oidSysUpTime, berUintTLV(berTagTimeTicks, 360000)}, // 3600s
		{oidSysName, encodeBEROctetString([]byte("core-agg-sw"))},
		{oidEntPhysModelName + ".1", encodeBEROctetString([]byte("CRS309-1G-8S+IN"))},
		{oidEntPhysSoftwareRev + ".1", encodeBEROctetString([]byte("7.18"))},
		{oidHRProcessorLoad + ".1", encodeBERInt(22)},
		{oidHRProcessorLoad + ".2", encodeBERInt(18)},
		{oidHRStorageType + ".1", encodeBEROID(oidHRStorageRAMType)},
		{oidHRStorageDescr + ".1", encodeBEROctetString([]byte("Main Memory"))},
		{oidHRStorageAllocUnits + ".1", encodeBERInt(1024)},
		{oidHRStorageSize + ".1", encodeBERInt(1000)},
		{oidHRStorageUsed + ".1", encodeBERInt(400)},
		{oidHRStorageType + ".2", encodeBEROID(oidHRStorageFixedDisk)},
		{oidHRStorageDescr + ".2", encodeBEROctetString([]byte("/"))},
		{oidHRStorageAllocUnits + ".2", encodeBERInt(4096)},
		{oidHRStorageSize + ".2", encodeBERInt(10000)},
		{oidHRStorageUsed + ".2", encodeBERInt(3000)},
		{oidMikroTikCPUTemp, encodeBERInt(465)}, // 46.5 C
		// Interface 1: loopback (filtered out)
		{oidIFDescr + ".1", encodeBEROctetString([]byte("lo"))},
		{oidIFType + ".1", encodeBERInt(24)},
		// Interface 2: SFP+ 10G port (UP, PoE active, LLDP neighbor)
		{oidIFDescr + ".2", encodeBEROctetString([]byte("sfp-sfpplus1"))},
		{oidIFName + ".2", encodeBEROctetString([]byte("sfp-sfpplus1"))},
		{oidIFAlias + ".2", encodeBEROctetString([]byte("Uplink to UDM"))},
		{oidIFType + ".2", encodeBERInt(6)},
		{oidIFHighSpeed + ".2", berUintTLV(berTagGauge32, 10000)},
		{oidIFPhysAddress + ".2", encodeBEROctetString([]byte{0x02, 0x00, 0x5e, 0x11, 0x22, 0x33})},
		{oidIFAdminStatus + ".2", encodeBERInt(1)},
		{oidIFOperStatus + ".2", encodeBERInt(1)},
		{oidIFHCInOctets + ".2", berUintTLV(berTagCounter64, 5000000)},
		{oidIFHCOutOctets + ".2", berUintTLV(berTagCounter64, 2500000)},
		// PoE + LLDP on port 1
		{oidPethPsePortAdminEnable + ".1.1", encodeBERInt(1)},
		{oidPethPsePortDetectStatus + ".1.1", encodeBERInt(3)},
		{oidPethMainPseConsumption + ".1", berUintTLV(berTagGauge32, 42)},
		{oidDot1dBasePortIfIndex + ".1", encodeBERInt(2)},
		{oidLLDPRemSysName + ".0.1.1", encodeBEROctetString([]byte("gw-core-01"))},
		{oidLLDPRemPortID + ".0.1.1", encodeBEROctetString([]byte("Port 10"))},
		{oidLLDPRemChassisID + ".0.1.1", encodeBEROctetString([]byte{0x02, 0x00, 0x5e, 0x00, 0x00, 0x01})},
	}

	addr, stop := startMockSNMPAgent(t, "lab-comm", "snmpadmin", snmpAuthSHA256, "AuthSecret!123", snmpPrivAES128, "PrivSecret!456", entries)
	defer stop()

	p := newSNMPProvider()
	verifySnap := func(label string, snap store.SnapshotPayload) {
		t.Helper()
		if len(snap.Devices) != 1 {
			t.Fatalf("%s: expected 1 device, got %d", label, len(snap.Devices))
		}
		d := snap.Devices[0]
		if d.Name != "core-agg-sw" || d.Model != "CRS309-1G-8S+IN" || d.Firmware != "7.18" || d.Kind != "snmp_switch" {
			t.Fatalf("%s: unexpected device: %+v", label, d)
		}
		if d.UptimeSec != 3600 || math.Abs(d.CPUPct-20.0) > 0.2 || math.Abs(d.MemPct-40.0) > 0.2 || math.Abs(d.TempC-46.5) > 0.1 {
			t.Fatalf("%s: unexpected metrics: uptime=%d cpu=%.1f mem=%.1f temp=%.1f", label, d.UptimeSec, d.CPUPct, d.MemPct, d.TempC)
		}
		if !d.PoEWattsKnown || d.PoETotalW != 42 || d.MAC != "02:00:5e:11:22:33" {
			t.Fatalf("%s: unexpected PoE/MAC: poe=%.1f (%v) mac=%q", label, d.PoETotalW, d.PoEWattsKnown, d.MAC)
		}
		if len(snap.Ports) != 1 || snap.Ports[0].Connector != "SFP+" || snap.Ports[0].SpeedMbps != 10000 || !snap.Ports[0].PoEActive || snap.Ports[0].LLDPNeighborName != "gw-core-01" {
			t.Fatalf("%s: unexpected ports: %+v", label, snap.Ports)
		}
		if port := snap.Ports[0]; port.LLDPNeighborPort != "Port 10" || port.LLDPNeighborMAC != "02:00:5e:00:00:01" {
			t.Fatalf("%s: unexpected LLDP neighbour: %+v", label, port)
		}
		if len(snap.Pools) != 1 || snap.Pools[0].PoolName != "/" {
			t.Fatalf("%s: unexpected disk pools: %+v", label, snap.Pools)
		}
	}

	// 1. SNMPv2c poll.
	snapV2, err := p.Poll(context.Background(), nil, store.Integration{
		ID:      51,
		SiteID:  1,
		Kind:    "snmp",
		BaseURL: addr,
		SiteRef: "v2c",
		APIKey:  "lab-comm",
	}, nil)
	if err != nil {
		t.Fatalf("SNMPv2c poll failed: %v", err)
	}
	verifySnap("v2c", snapV2)

	// 2. SNMPv3 authPriv (SHA-256 + AES-128) poll.
	snapV3, err := p.Poll(context.Background(), nil, store.Integration{
		ID:            52,
		SiteID:        1,
		Kind:          "snmp",
		BaseURL:       addr,
		SiteRef:       FormatSNMPProfile("v3", "sha256", "aes128"),
		Username:      "snmpadmin",
		APIKey:        "AuthSecret!123",
		LocalPassword: "PrivSecret!456",
	}, nil)
	if err != nil {
		t.Fatalf("SNMPv3 authPriv poll failed: %v", err)
	}
	verifySnap("v3-authPriv", snapV3)

	// 3. Wrong SNMPv3 auth passphrase must fail cleanly (never succeed silently).
	badCtx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	_, err = p.Poll(badCtx, nil, store.Integration{
		ID:            53,
		SiteID:        1,
		Kind:          "snmp",
		BaseURL:       addr,
		SiteRef:       "v3:sha256:aes128",
		Username:      "snmpadmin",
		APIKey:        "WrongPassword",
		LocalPassword: "PrivSecret!456",
	}, nil)
	if err == nil {
		t.Fatal("expected SNMPv3 poll with wrong auth passphrase to fail")
	}
	if !strings.Contains(err.Error(), "snmp") && !strings.Contains(err.Error(), "deadline") && !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("unexpected error for wrong SNMPv3 password: %v", err)
	}
}

// LLDP numbers the ports of a switch in its own way, so a neighbour must not end up on the wrong one.
func TestSNMPNeighboursAreOnTheirInterface(t *testing.T) {
	ports := []mockSNMPEntry{
		{oidSysDescr, encodeBEROctetString([]byte("Linux switch"))},
		{oidSysName, encodeBEROctetString([]byte("sw"))},
		{oidIFDescr + ".1", encodeBEROctetString([]byte("lo"))},
		{oidIFType + ".1", encodeBERInt(24)},
	}
	for i, name := range []string{"swp1", "swp2", "swp3", "vmbr0"} {
		at := fmt.Sprintf(".%d", i+2)
		ports = append(ports,
			mockSNMPEntry{oidIFDescr + at, encodeBEROctetString([]byte(name))},
			mockSNMPEntry{oidIFType + at, encodeBERInt(6)},
			mockSNMPEntry{oidIFOperStatus + at, encodeBERInt(1)})
	}
	address := func(last byte) []byte { return encodeBEROctetString([]byte{0x02, 0x00, 0x5e, 0x00, 0x00, last}) }
	neighbour := func(port, index int, name string) []mockSNMPEntry {
		at := fmt.Sprintf(".0.%d.%d", port, index)
		return []mockSNMPEntry{
			{oidLLDPRemSysName + at, encodeBEROctetString([]byte(name))},
			{oidLLDPRemChassisID + at, address(name[0])},
			// lldpd sends the address of the interface as its ID.
			{oidLLDPRemPortID + at, address(0x34)},
			{oidLLDPRemPortDesc + at, encodeBEROctetString([]byte("eno1"))},
		}
	}
	for _, tc := range []struct {
		name    string
		entries []mockSNMPEntry
		want    map[string]string
	}{
		{"by ifIndex", slices.Concat(neighbour(2, 1, "nas"), neighbour(3, 1, "pve")), map[string]string{"swp1": "nas eno1", "swp2": "pve eno1"}},
		{"by ifIndex, one of them on a bridge", slices.Concat(neighbour(2, 1, "nas"), neighbour(5, 1, "vm")), map[string]string{"swp1": "nas eno1"}},
		{"by place", slices.Concat(neighbour(1, 1, "nas"), neighbour(3, 1, "pve")), map[string]string{"swp1": "nas eno1", "swp3": "pve eno1"}},
		{"by the table of local ports", slices.Concat(neighbour(2, 1, "nas"), neighbour(3, 1, "pve"), []mockSNMPEntry{
			{oidLLDPLocPortID + ".2", encodeBEROctetString([]byte("swp3"))},
			{oidLLDPLocPortID + ".3", address(0x99)},
			{oidLLDPLocPortDesc + ".3", encodeBEROctetString([]byte("swp1"))},
		}), map[string]string{"swp3": "nas eno1", "swp1": "pve eno1"}},
		{"the table says it's on a bridge", slices.Concat(neighbour(1, 1, "vm"), []mockSNMPEntry{
			{oidLLDPLocPortID + ".1", encodeBEROctetString([]byte("vmbr0"))},
		}), map[string]string{}},
		{"the table has one interface twice", slices.Concat(neighbour(2, 1, "nas"), neighbour(3, 1, "pve"), []mockSNMPEntry{
			{oidLLDPLocPortID + ".2", encodeBEROctetString([]byte("swp1"))},
			{oidLLDPLocPortID + ".3", encodeBEROctetString([]byte("swp1"))},
		}), map[string]string{}},
		{"two neighbours on one port", slices.Concat(neighbour(2, 1, "phone"), neighbour(2, 2, "desk")), map[string]string{"swp1": "phone, desk "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, stop := startMockSNMPAgent(t, "lab", "none", snmpAuthSHA256, "AuthSecret!123", snmpPrivAES128, "PrivSecret!456", slices.Concat(ports, tc.entries))
			defer stop()
			snap, err := newSNMPProvider().Poll(t.Context(), nil, store.Integration{ID: 60, SiteID: 1, Kind: "snmp", BaseURL: addr, SiteRef: "v2c", APIKey: "lab"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]string{}
			for _, p := range snap.Ports {
				if p.LLDPNeighborName != "" {
					got[p.Name] = p.LLDPNeighborName + " " + p.LLDPNeighborPort
				}
			}
			if !maps.Equal(got, tc.want) {
				t.Errorf("neighbours = %v, want %v", got, tc.want)
			}
		})
	}
}

// PoE ports have numbers of their own. They show on an interface only when the switch leaves no doubt
// which one it is.
func TestSNMPPoEIsOnItsInterface(t *testing.T) {
	type iface struct {
		index int
		name  string
	}
	run := func(first int, names ...string) (out []iface) {
		for i, name := range names {
			out = append(out, iface{first + i, name})
		}
		return out
	}
	for _, tc := range []struct {
		name       string
		interfaces []iface
		portTable  map[int]int // ifIndex by port number
		poe        []string    // box.port; a * gives power, the others could
		want       []string
	}{
		{"port numbers after a loopback", run(1, "lo", "swp1", "swp2", "swp3"), map[int]int{1: 2, 2: 3, 3: 4}, []string{"1.1", "1.2*", "1.3"}, []string{"swp1", "swp2*", "swp3"}},
		{"port numbers, interfaces from 10101", run(10101, "Gi0/1", "Gi0/2", "Gi0/3"), map[int]int{1: 10101, 2: 10102, 3: 10103}, []string{"1.1", "1.2*"}, []string{"Gi0/1", "Gi0/2*"}},
		{"the ifIndexes", run(10101, "Gi0/1", "Gi0/2", "Gi0/3"), map[int]int{1: 10101, 2: 10102, 3: 10103}, []string{"1.10101", "1.10103*"}, []string{"Gi0/1", "Gi0/3*"}},
		{"port numbers that are the ifIndexes", run(1, "1", "2", "3"), map[int]int{1: 1, 2: 2, 3: 3}, []string{"1.1", "1.2*"}, []string{"1", "2*"}},
		{"one port isn't in the table", run(1, "1", "2", "3"), map[int]int{1: 1, 3: 3}, []string{"1.1*", "1.2*", "1.3"}, []string{"1*", "3"}},
		{"could be either", run(1, "mgmt", "port1", "port2", "port3"), map[int]int{1: 2, 2: 3, 3: 4}, []string{"1.1", "1.2*"}, nil},
		{"could be either, up to the last port", run(1, "lo", "swp1", "swp2", "swp3"), map[int]int{1: 2, 2: 3, 3: 4}, []string{"1.3*"}, nil},
		{"could be either, with half a table", run(1, "mgmt", "port1", "port2", "port3"), map[int]int{2: 3}, []string{"1.1", "1.3*"}, nil},
		{"two ports are one interface", run(11, "1", "2", "bond"), map[int]int{1: 11, 2: 13, 3: 13}, []string{"1.1", "1.2", "1.3*"}, []string{"1"}},
		{"no table", run(1, "1", "2", "3"), nil, []string{"1.1", "1.2*"}, nil},
		{"a stack that counts from 1 in each box", run(1, "1/1", "1/2", "2/1", "2/2"), map[int]int{1: 1, 2: 2, 3: 3, 4: 4}, []string{"1.1", "1.2", "2.1*", "2.2"}, nil},
		{"a stack where only the second box has PoE", run(1, "1/1", "1/2", "2/1", "2/2"), map[int]int{1: 1, 2: 2, 3: 3, 4: 4}, []string{"2.1*", "2.2"}, nil},
		{"a chassis that counts on in the next module", []iface{{1, "A1"}, {2, "A2"}, {33, "B1"}, {34, "B2"}}, map[int]int{1: 1, 2: 2, 33: 33, 34: 34}, []string{"1.1", "1.2*", "2.33", "2.34*"}, []string{"A1", "A2*", "B1", "B2*"}},
		{"a stack with ifIndexes", []iface{{1001, "1/1"}, {2001, "2/1"}}, map[int]int{1: 1001, 2: 2001}, []string{"1.1001", "2.2001*"}, []string{"1/1", "2/1*"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries := []mockSNMPEntry{{oidSysDescr, encodeBEROctetString([]byte("switch"))}, {oidSysName, encodeBEROctetString([]byte("sw"))}}
			for _, in := range tc.interfaces {
				at, kind := fmt.Sprintf(".%d", in.index), int64(6)
				if in.name == "lo" {
					kind = 24
				}
				entries = append(entries, mockSNMPEntry{oidIFDescr + at, encodeBEROctetString([]byte(in.name))}, mockSNMPEntry{oidIFType + at, encodeBERInt(kind)})
			}
			for port, index := range tc.portTable {
				entries = append(entries, mockSNMPEntry{fmt.Sprintf("%s.%d", oidDot1dBasePortIfIndex, port), encodeBERInt(int64(index))})
			}
			for _, p := range tc.poe {
				at, active := strings.CutSuffix(p, "*")
				status := int64(2) // searching
				if active {
					status = 3
				}
				entries = append(entries, mockSNMPEntry{oidPethPsePortAdminEnable + "." + at, encodeBERInt(1)}, mockSNMPEntry{oidPethPsePortDetectStatus + "." + at, encodeBERInt(status)})
			}
			addr, stop := startMockSNMPAgent(t, "lab", "none", snmpAuthSHA256, "AuthSecret!123", snmpPrivAES128, "PrivSecret!456", entries)
			defer stop()
			snap, err := newSNMPProvider().Poll(t.Context(), nil, store.Integration{ID: 60, SiteID: 1, Kind: "snmp", BaseURL: addr, SiteRef: "v2c", APIKey: "lab"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, p := range snap.Ports {
				if p.PoEActive {
					got = append(got, p.Name+"*")
				} else if p.PoEEnabled {
					got = append(got, p.Name)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("PoE on %q, want %q", got, tc.want)
			}
		})
	}
}
