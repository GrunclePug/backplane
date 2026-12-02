package integrations

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/des"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// ASN.1 BER tag constants used by SNMPv2c and SNMPv3.
const (
	berTagInteger     byte = 0x02
	berTagOctetString byte = 0x04
	berTagNull        byte = 0x05
	berTagOID         byte = 0x06
	berTagSequence    byte = 0x30

	berTagIPAddress byte = 0x40
	berTagCounter32 byte = 0x41
	berTagGauge32   byte = 0x42
	berTagTimeTicks byte = 0x43
	berTagOpaque    byte = 0x44
	berTagCounter64 byte = 0x46

	berTagNoSuchObject   byte = 0x80
	berTagNoSuchInstance byte = 0x81
	berTagEndOfMibView   byte = 0x82

	berTagGetRequest     byte = 0xa0
	berTagGetNextRequest byte = 0xa1
	berTagGetResponse    byte = 0xa2
	berTagGetBulkRequest byte = 0xa5
	berTagReport         byte = 0xa8
)

const (
	snmpVer2c = 1
	snmpVer3  = 3

	snmpUSMNotInTimeWindowsOID = "1.3.6.1.6.3.15.1.1.2.0"
	snmpUSMUnknownEngineIDOID  = "1.3.6.1.6.3.15.1.1.4.0"
)

var snmpGlobalMsgSeq atomic.Int32

func nextSNMPID() int32 {
	v := snmpGlobalMsgSeq.Add(1)
	if v <= 0 {
		v = 1
	}
	return (v & 0x7fffffff)
}

type snmpAuthProto string

const (
	snmpAuthNone   snmpAuthProto = "none"
	snmpAuthMD5    snmpAuthProto = "md5"
	snmpAuthSHA1   snmpAuthProto = "sha1"
	snmpAuthSHA224 snmpAuthProto = "sha224"
	snmpAuthSHA256 snmpAuthProto = "sha256"
	snmpAuthSHA384 snmpAuthProto = "sha384"
	snmpAuthSHA512 snmpAuthProto = "sha512"
)

type snmpPrivProto string

const (
	snmpPrivNone   snmpPrivProto = "none"
	snmpPrivDES    snmpPrivProto = "des"
	snmpPrivAES128 snmpPrivProto = "aes128"
	snmpPrivAES192 snmpPrivProto = "aes192"
	snmpPrivAES256 snmpPrivProto = "aes256"
)

type snmpClientConfig struct {
	Target      string
	Version     int // 2 or 3
	Community   string
	Username    string
	AuthProto   snmpAuthProto
	AuthPass    string
	PrivProto   snmpPrivProto
	PrivPass    string
	ContextName string
	Timeout     time.Duration
	Retries     int
}

type snmpVarBind struct {
	OID   string
	Tag   byte
	Raw   []byte
	Int   int64
	Uint  uint64
	Bytes []byte
	Str   string
}

func (v snmpVarBind) isEndOrMissing() bool {
	return v.Tag == berTagNoSuchObject || v.Tag == berTagNoSuchInstance || v.Tag == berTagEndOfMibView || v.Tag == berTagNull
}

type snmpClient struct {
	cfg         snmpClientConfig
	conn        net.Conn
	engineID    []byte
	engineBoots int64
	engineTime  int64
	engineAt    time.Time
	authKul     []byte
	privKul     []byte
	saltSeq     uint64
}

func dialSNMP(ctx context.Context, cfg snmpClientConfig) (*snmpClient, error) {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 3 * time.Second
	}
	if cfg.Retries <= 0 {
		cfg.Retries = 1
	}
	if cfg.Version == 0 {
		cfg.Version = 2
	}
	if cfg.Version == 2 && cfg.Community == "" {
		cfg.Community = "public"
	}

	dialer := &net.Dialer{Timeout: cfg.Timeout}
	conn, err := dialer.DialContext(ctx, "udp", cfg.Target)
	if err != nil {
		return nil, fmt.Errorf("dial snmp %s: %w", cfg.Target, err)
	}

	c := &snmpClient{
		cfg:  cfg,
		conn: conn,
	}
	var seed [8]byte
	_, _ = rand.Read(seed[:])
	c.saltSeq = binary.BigEndian.Uint64(seed[:])

	if cfg.Version == 3 {
		if err := c.discoverEngine(ctx); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("snmpv3 engine discovery (%s): %w", cfg.Target, err)
		}
		if err := c.deriveKeys(); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	return c, nil
}

func (c *snmpClient) Close() error {
	if c.conn != nil {
		return c.conn.Close()
	}
	return nil
}

func (c *snmpClient) currentEngineTime() int64 {
	if c.engineAt.IsZero() {
		return c.engineTime
	}
	return c.engineTime + int64(time.Since(c.engineAt).Seconds())
}

func (c *snmpClient) discoverEngine(ctx context.Context) error {
	reqID := nextSNMPID()
	pdu := encodePDU(berTagGetRequest, reqID, 0, 0, nil)
	scoped := encodeScopedPDU(nil, "", pdu)
	usm := encodeUSMParams(nil, 0, 0, "", nil, nil)
	msg := encodeSNMPv3Message(nextSNMPID(), 0x04, usm, scoped, false)

	respRaw, err := c.roundTripRaw(ctx, msg)
	if err != nil {
		return err
	}
	parsed, err := decodeSNMPv3Message(respRaw, nil, snmpAuthNone, nil, snmpPrivNone)
	if err != nil {
		return err
	}
	if len(parsed.engineID) == 0 {
		return errors.New("agent returned empty authoritative engineID")
	}
	c.engineID = parsed.engineID
	c.engineBoots = parsed.engineBoots
	c.engineTime = parsed.engineTime
	c.engineAt = time.Now()
	return nil
}

func (c *snmpClient) deriveKeys() error {
	if c.cfg.AuthProto == "" {
		c.cfg.AuthProto = snmpAuthNone
	}
	if c.cfg.PrivProto == "" {
		c.cfg.PrivProto = snmpPrivNone
	}
	if c.cfg.PrivProto != snmpPrivNone && c.cfg.AuthProto == snmpAuthNone {
		return errors.New("snmpv3 privacy requires an authentication protocol")
	}
	if c.cfg.AuthProto != snmpAuthNone {
		if c.cfg.AuthPass == "" {
			return errors.New("snmpv3 authentication passphrase is required")
		}
		kul, err := localizeSNMPKey(c.cfg.AuthProto, c.cfg.AuthPass, c.engineID)
		if err != nil {
			return err
		}
		c.authKul = kul
	}
	if c.cfg.PrivProto != snmpPrivNone {
		if c.cfg.PrivPass == "" {
			return errors.New("snmpv3 privacy passphrase is required")
		}
		kul, err := localizeSNMPKey(c.cfg.AuthProto, c.cfg.PrivPass, c.engineID)
		if err != nil {
			return err
		}
		keyLen := privKeyLen(c.cfg.PrivProto)
		c.privKul = extendSNMPPrivKey(c.cfg.AuthProto, kul, keyLen)
	}
	return nil
}

// Get fetches one or more exact OIDs in a single SNMP GetRequest.
func (c *snmpClient) Get(ctx context.Context, oids ...string) ([]snmpVarBind, error) {
	if len(oids) == 0 {
		return nil, nil
	}
	vbs := make([]snmpVarBind, len(oids))
	for i, oid := range oids {
		vbs[i] = snmpVarBind{OID: oid, Tag: berTagNull}
	}
	resp, err := c.sendPDU(ctx, berTagGetRequest, 0, 0, vbs)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// Walk traverses every OID under rootOID using GetBulk (with GetNext fallback) and strict cycle protection.
func (c *snmpClient) Walk(ctx context.Context, rootOID string, maxEntries int) ([]snmpVarBind, error) {
	root := strings.TrimPrefix(strings.TrimSpace(rootOID), ".")
	if maxEntries <= 0 {
		maxEntries = 1024
	}
	prefix := root + "."
	curOID := root
	var out []snmpVarBind
	seen := make(map[string]bool)
	useBulk := true

	for len(out) < maxEntries {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		var vbs []snmpVarBind
		var err error
		if useBulk {
			vbs, err = c.sendPDU(ctx, berTagGetBulkRequest, 0, 20, []snmpVarBind{{OID: curOID, Tag: berTagNull}})
			if err != nil && len(out) == 0 {
				// Some minimalist agents reject GetBulk; fall back seamlessly to GetNext.
				useBulk = false
				continue
			}
		} else {
			vbs, err = c.sendPDU(ctx, berTagGetNextRequest, 0, 0, []snmpVarBind{{OID: curOID, Tag: berTagNull}})
		}
		if err != nil {
			return out, err
		}
		if len(vbs) == 0 {
			break
		}
		advanced := false
		for _, vb := range vbs {
			if vb.Tag == berTagEndOfMibView {
				return out, nil
			}
			oid := strings.TrimPrefix(vb.OID, ".")
			if oid != root && !strings.HasPrefix(oid, prefix) {
				return out, nil
			}
			if seen[oid] || compareOID(oid, curOID) <= 0 {
				return out, nil
			}
			seen[oid] = true
			curOID = oid
			advanced = true
			if !vb.isEndOrMissing() {
				out = append(out, vb)
				if len(out) >= maxEntries {
					return out, nil
				}
			}
		}
		if !advanced {
			break
		}
	}
	return out, nil
}

func (c *snmpClient) sendPDU(ctx context.Context, pduTag byte, nonRep, maxRep int32, reqVBs []snmpVarBind) ([]snmpVarBind, error) {
	if c.cfg.Version == 2 {
		return c.sendV2c(ctx, pduTag, nonRep, maxRep, reqVBs)
	}
	return c.sendV3(ctx, pduTag, nonRep, maxRep, reqVBs, true)
}

func (c *snmpClient) sendV2c(ctx context.Context, pduTag byte, nonRep, maxRep int32, reqVBs []snmpVarBind) ([]snmpVarBind, error) {
	reqID := nextSNMPID()
	pdu := encodePDU(pduTag, reqID, nonRep, maxRep, reqVBs)
	var body bytes.Buffer
	body.Write(encodeBERInt(snmpVer2c))
	body.Write(encodeBEROctetString([]byte(c.cfg.Community)))
	body.Write(pdu)
	msg := wrapBERTLV(berTagSequence, body.Bytes())

	raw, err := c.roundTripRaw(ctx, msg)
	if err != nil {
		return nil, err
	}
	_, pduOut, err := decodeSNMPv2cMessage(raw)
	if err != nil {
		return nil, err
	}
	if pduOut.requestID != reqID {
		return nil, fmt.Errorf("snmpv2c mismatched request id: got %d want %d", pduOut.requestID, reqID)
	}
	if pduOut.errStatus != 0 && pduTag != berTagGetBulkRequest {
		return nil, fmt.Errorf("snmpv2c error status %d at index %d", pduOut.errStatus, pduOut.errIndex)
	}
	return pduOut.varbinds, nil
}

func (c *snmpClient) sendV3(ctx context.Context, pduTag byte, nonRep, maxRep int32, reqVBs []snmpVarBind, allowTimeSyncRetry bool) ([]snmpVarBind, error) {
	reqID := nextSNMPID()
	msgID := nextSNMPID()
	pdu := encodePDU(pduTag, reqID, nonRep, maxRep, reqVBs)
	scoped := encodeScopedPDU(c.engineID, c.cfg.ContextName, pdu)

	var flags byte = 0x04 // reportable
	useAuth := c.cfg.AuthProto != snmpAuthNone
	usePriv := c.cfg.PrivProto != snmpPrivNone
	if useAuth {
		flags |= 0x01
	}
	if usePriv {
		flags |= 0x02
	}

	boots := c.engineBoots
	engTime := c.currentEngineTime()

	var privParams []byte
	msgData := scoped
	if usePriv {
		c.saltSeq++
		var encErr error
		msgData, privParams, encErr = encryptSNMPPriv(c.cfg.PrivProto, c.privKul, uint32(boots), uint32(engTime), c.saltSeq, scoped)
		if encErr != nil {
			return nil, fmt.Errorf("snmpv3 encrypt: %w", encErr)
		}
	}

	macLen := authMACLen(c.cfg.AuthProto)
	placeholderAuth := make([]byte, macLen)
	usm := encodeUSMParams(c.engineID, boots, engTime, c.cfg.Username, placeholderAuth, privParams)
	msg := encodeSNMPv3Message(msgID, flags, usm, msgData, usePriv)

	if useAuth {
		mac, err := computeSNMPHMAC(c.cfg.AuthProto, c.authKul, msg)
		if err != nil {
			return nil, err
		}
		// Locate placeholder auth params inside msg by finding the exact USM TLV slice.
		idx := bytes.Index(msg, usm)
		if idx < 0 {
			return nil, errors.New("internal error locating USM block for signing")
		}
		authOff, err := findUSMAuthParamOffset(usm)
		if err != nil {
			return nil, err
		}
		copy(msg[idx+authOff:idx+authOff+macLen], mac)
	}

	raw, err := c.roundTripRaw(ctx, msg)
	if err != nil {
		return nil, err
	}
	parsed, err := decodeSNMPv3Message(raw, c.authKul, c.cfg.AuthProto, c.privKul, c.cfg.PrivProto)
	if err != nil {
		return nil, err
	}
	if len(parsed.engineID) > 0 {
		c.engineID = parsed.engineID
		c.engineBoots = parsed.engineBoots
		c.engineTime = parsed.engineTime
		c.engineAt = time.Now()
	}
	if parsed.pdu.tag == berTagReport {
		for _, vb := range parsed.pdu.varbinds {
			if vb.OID == snmpUSMNotInTimeWindowsOID && allowTimeSyncRetry {
				return c.sendV3(ctx, pduTag, nonRep, maxRep, reqVBs, false)
			}
			if vb.OID == snmpUSMUnknownEngineIDOID && allowTimeSyncRetry {
				if err := c.deriveKeys(); err == nil {
					return c.sendV3(ctx, pduTag, nonRep, maxRep, reqVBs, false)
				}
			}
		}
		if len(parsed.pdu.varbinds) > 0 {
			vb := parsed.pdu.varbinds[0]
			return nil, fmt.Errorf("snmpv3 report %s (value=%d)", vb.OID, vb.Uint)
		}
		return nil, errors.New("snmpv3 agent returned report PDU")
	}
	if parsed.pdu.requestID != reqID {
		return nil, fmt.Errorf("snmpv3 mismatched request id: got %d want %d", parsed.pdu.requestID, reqID)
	}
	if parsed.pdu.errStatus != 0 && pduTag != berTagGetBulkRequest {
		return nil, fmt.Errorf("snmpv3 error status %d at index %d", parsed.pdu.errStatus, parsed.pdu.errIndex)
	}
	return parsed.pdu.varbinds, nil
}

func (c *snmpClient) roundTripRaw(ctx context.Context, pkt []byte) ([]byte, error) {
	buf := make([]byte, 65535)
	var lastErr error
	attempts := c.cfg.Retries + 1
	for attempt := 0; attempt < attempts; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		dl := time.Now().Add(c.cfg.Timeout)
		if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
			dl = ctxDL
		}
		if err := c.conn.SetDeadline(dl); err != nil {
			return nil, err
		}
		if _, err := c.conn.Write(pkt); err != nil {
			lastErr = err
			continue
		}
		n, err := c.conn.Read(buf)
		if err != nil {
			lastErr = err
			continue
		}
		out := make([]byte, n)
		copy(out, buf[:n])
		return out, nil
	}
	return nil, fmt.Errorf("snmp udp request failed: %w", lastErr)
}

// --- SNMPv3 USM Key Localization, HMAC, and Privacy (RFC 3414 / 3826 / 7860) ---

func newSNMPHash(proto snmpAuthProto) (func() hash.Hash, error) {
	switch proto {
	case snmpAuthMD5:
		return md5.New, nil
	case snmpAuthSHA1:
		return sha1.New, nil
	case snmpAuthSHA224:
		return sha256.New224, nil
	case snmpAuthSHA256:
		return sha256.New, nil
	case snmpAuthSHA384:
		return sha512.New384, nil
	case snmpAuthSHA512:
		return sha512.New, nil
	default:
		return nil, fmt.Errorf("unsupported snmpv3 auth protocol %q", proto)
	}
}

func authMACLen(proto snmpAuthProto) int {
	switch proto {
	case snmpAuthMD5, snmpAuthSHA1:
		return 12
	case snmpAuthSHA224:
		return 16
	case snmpAuthSHA256:
		return 24
	case snmpAuthSHA384:
		return 32
	case snmpAuthSHA512:
		return 48
	default:
		return 0
	}
}

func privKeyLen(proto snmpPrivProto) int {
	switch proto {
	case snmpPrivDES, snmpPrivAES128:
		return 16
	case snmpPrivAES192:
		return 24
	case snmpPrivAES256:
		return 32
	default:
		return 0
	}
}

func localizeSNMPKey(proto snmpAuthProto, password string, engineID []byte) ([]byte, error) {
	newH, err := newSNMPHash(proto)
	if err != nil {
		return nil, err
	}
	pw := []byte(password)
	if len(pw) == 0 {
		return nil, errors.New("empty snmpv3 passphrase")
	}
	// RFC 3414 §2.6: hash password repeated to exactly 1,048,576 bytes.
	h := newH()
	var buf [64]byte
	const target = 1048576
	pos := 0
	for count := 0; count < target; {
		n := min(len(buf), target-count)
		for i := 0; i < n; i++ {
			buf[i] = pw[pos]
			pos++
			if pos == len(pw) {
				pos = 0
			}
		}
		_, _ = h.Write(buf[:n])
		count += n
	}
	ku := h.Sum(nil)

	// Localize with authoritative engineID: Kul = H(Ku || engineID || Ku).
	h2 := newH()
	_, _ = h2.Write(ku)
	_, _ = h2.Write(engineID)
	_, _ = h2.Write(ku)
	return h2.Sum(nil), nil
}

func extendSNMPPrivKey(authProto snmpAuthProto, kul []byte, wantLen int) []byte {
	if len(kul) >= wantLen {
		return append([]byte(nil), kul[:wantLen]...)
	}
	newH, err := newSNMPHash(authProto)
	if err != nil {
		return kul
	}
	out := append([]byte(nil), kul...)
	for len(out) < wantLen {
		h := newH()
		_, _ = h.Write(out)
		out = append(out, h.Sum(nil)...)
	}
	return out[:wantLen]
}

func computeSNMPHMAC(proto snmpAuthProto, authKul, msg []byte) ([]byte, error) {
	newH, err := newSNMPHash(proto)
	if err != nil {
		return nil, err
	}
	m := hmac.New(newH, authKul)
	_, _ = m.Write(msg)
	sum := m.Sum(nil)
	macLen := authMACLen(proto)
	if len(sum) < macLen {
		return nil, errors.New("short HMAC digest")
	}
	return sum[:macLen], nil
}

// aesCFB128Crypt implements RFC 3826 AES-CFB128 directly over cipher.Block
// (avoiding deprecated cipher.NewCFBEncrypter/NewCFBDecrypter).
func aesCFB128Crypt(key, iv, src []byte, encrypt bool) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(iv) != aes.BlockSize {
		return nil, errors.New("invalid AES-CFB128 IV length")
	}
	dst := make([]byte, len(src))
	var feedback [aes.BlockSize]byte
	var ks [aes.BlockSize]byte
	copy(feedback[:], iv)

	for off := 0; off < len(src); off += aes.BlockSize {
		block.Encrypt(ks[:], feedback[:])
		n := min(aes.BlockSize, len(src)-off)
		for i := 0; i < n; i++ {
			dst[off+i] = src[off+i] ^ ks[i]
		}
		if n == aes.BlockSize {
			if encrypt {
				copy(feedback[:], dst[off:off+aes.BlockSize])
			} else {
				copy(feedback[:], src[off:off+aes.BlockSize])
			}
		}
	}
	return dst, nil
}

func encryptSNMPPriv(proto snmpPrivProto, key []byte, boots, engTime uint32, salt uint64, plaintext []byte) (ciphertext, privParams []byte, err error) {
	switch proto {
	case snmpPrivAES128, snmpPrivAES192, snmpPrivAES256:
		privParams = make([]byte, 8)
		binary.BigEndian.PutUint64(privParams, salt)
		iv := make([]byte, 16)
		binary.BigEndian.PutUint32(iv[0:4], boots)
		binary.BigEndian.PutUint32(iv[4:8], engTime)
		copy(iv[8:16], privParams)
		ct, err := aesCFB128Crypt(key, iv, plaintext, true)
		return ct, privParams, err
	case snmpPrivDES:
		if len(key) < 16 {
			return nil, nil, errors.New("DES privacy key too short")
		}
		block, err := des.NewCipher(key[:8])
		if err != nil {
			return nil, nil, err
		}
		privParams = make([]byte, 8)
		binary.BigEndian.PutUint32(privParams[0:4], boots)
		binary.BigEndian.PutUint32(privParams[4:8], uint32(salt))
		iv := make([]byte, 8)
		for i := 0; i < 8; i++ {
			iv[i] = key[8+i] ^ privParams[i]
		}
		padded := append([]byte(nil), plaintext...)
		if rem := len(padded) % des.BlockSize; rem != 0 {
			padded = append(padded, make([]byte, des.BlockSize-rem)...)
		}
		ct := make([]byte, len(padded))
		cipher.NewCBCEncrypter(block, iv).CryptBlocks(ct, padded)
		return ct, privParams, nil
	default:
		return nil, nil, fmt.Errorf("unsupported snmpv3 privacy protocol %q", proto)
	}
}

func decryptSNMPPriv(proto snmpPrivProto, key []byte, boots, engTime uint32, privParams, ciphertext []byte) ([]byte, error) {
	switch proto {
	case snmpPrivAES128, snmpPrivAES192, snmpPrivAES256:
		if len(privParams) != 8 {
			return nil, errors.New("invalid AES privParams length")
		}
		iv := make([]byte, 16)
		binary.BigEndian.PutUint32(iv[0:4], boots)
		binary.BigEndian.PutUint32(iv[4:8], engTime)
		copy(iv[8:16], privParams)
		return aesCFB128Crypt(key, iv, ciphertext, false)
	case snmpPrivDES:
		if len(key) < 16 || len(privParams) != 8 || len(ciphertext)%des.BlockSize != 0 {
			return nil, errors.New("invalid DES ciphertext or privParams")
		}
		block, err := des.NewCipher(key[:8])
		if err != nil {
			return nil, err
		}
		iv := make([]byte, 8)
		for i := 0; i < 8; i++ {
			iv[i] = key[8+i] ^ privParams[i]
		}
		pt := make([]byte, len(ciphertext))
		cipher.NewCBCDecrypter(block, iv).CryptBlocks(pt, ciphertext)
		return pt, nil
	default:
		return nil, fmt.Errorf("unsupported snmpv3 privacy protocol %q", proto)
	}
}

// --- ASN.1 BER Encoding & Decoding ---

func wrapBERTLV(tag byte, val []byte) []byte {
	n := len(val)
	var lenBytes []byte
	if n < 128 {
		lenBytes = []byte{byte(n)}
	} else {
		var tmp [8]byte
		i := len(tmp)
		for v := n; v > 0; v >>= 8 {
			i--
			tmp[i] = byte(v & 0xff)
		}
		cnt := len(tmp) - i
		lenBytes = make([]byte, 1+cnt)
		lenBytes[0] = byte(0x80 | cnt)
		copy(lenBytes[1:], tmp[i:])
	}
	out := make([]byte, 1+len(lenBytes)+n)
	out[0] = tag
	copy(out[1:], lenBytes)
	copy(out[1+len(lenBytes):], val)
	return out
}

func encodeBERInt(v int64) []byte {
	if v == 0 {
		return wrapBERTLV(berTagInteger, []byte{0})
	}
	var tmp [9]byte
	i := len(tmp)
	for {
		i--
		tmp[i] = byte(v & 0xff)
		v >>= 8
		if (v == 0 && tmp[i]&0x80 == 0) || (v == -1 && tmp[i]&0x80 != 0) {
			break
		}
	}
	return wrapBERTLV(berTagInteger, tmp[i:])
}

func encodeBEROctetString(b []byte) []byte {
	return wrapBERTLV(berTagOctetString, b)
}

func encodeBEROID(oid string) []byte {
	parts := strings.Split(strings.TrimPrefix(strings.TrimSpace(oid), "."), ".")
	if len(parts) < 2 {
		return wrapBERTLV(berTagOID, nil)
	}
	a, _ := strconv.ParseUint(parts[0], 10, 64)
	b, _ := strconv.ParseUint(parts[1], 10, 64)
	var buf bytes.Buffer
	buf.WriteByte(byte(40*a + b))
	for _, p := range parts[2:] {
		v, _ := strconv.ParseUint(p, 10, 64)
		if v == 0 {
			buf.WriteByte(0)
			continue
		}
		var tmp [10]byte
		i := len(tmp)
		for v > 0 {
			i--
			tmp[i] = byte(v & 0x7f)
			v >>= 7
		}
		for j := i; j < len(tmp)-1; j++ {
			buf.WriteByte(tmp[j] | 0x80)
		}
		buf.WriteByte(tmp[len(tmp)-1])
	}
	return wrapBERTLV(berTagOID, buf.Bytes())
}

func encodePDU(pduTag byte, reqID, errOrNonRep, idxOrMaxRep int32, vbs []snmpVarBind) []byte {
	var vbBuf bytes.Buffer
	for _, vb := range vbs {
		var entry bytes.Buffer
		entry.Write(encodeBEROID(vb.OID))
		entry.Write(wrapBERTLV(berTagNull, nil))
		vbBuf.Write(wrapBERTLV(berTagSequence, entry.Bytes()))
	}
	var pduBody bytes.Buffer
	pduBody.Write(encodeBERInt(int64(reqID)))
	pduBody.Write(encodeBERInt(int64(errOrNonRep)))
	pduBody.Write(encodeBERInt(int64(idxOrMaxRep)))
	pduBody.Write(wrapBERTLV(berTagSequence, vbBuf.Bytes()))
	return wrapBERTLV(pduTag, pduBody.Bytes())
}

func encodeScopedPDU(engineID []byte, contextName string, pdu []byte) []byte {
	var b bytes.Buffer
	b.Write(encodeBEROctetString(engineID))
	b.Write(encodeBEROctetString([]byte(contextName)))
	b.Write(pdu)
	return wrapBERTLV(berTagSequence, b.Bytes())
}

func encodeUSMParams(engineID []byte, boots, engTime int64, user string, authParams, privParams []byte) []byte {
	var b bytes.Buffer
	b.Write(encodeBEROctetString(engineID))
	b.Write(encodeBERInt(boots))
	b.Write(encodeBERInt(engTime))
	b.Write(encodeBEROctetString([]byte(user)))
	b.Write(encodeBEROctetString(authParams))
	b.Write(encodeBEROctetString(privParams))
	return wrapBERTLV(berTagSequence, b.Bytes())
}

func encodeSNMPv3Message(msgID int32, flags byte, usmSeq, msgData []byte, encrypted bool) []byte {
	var hdr bytes.Buffer
	hdr.Write(encodeBERInt(int64(msgID)))
	hdr.Write(encodeBERInt(65507))
	hdr.Write(encodeBEROctetString([]byte{flags}))
	hdr.Write(encodeBERInt(3)) // USM

	var msg bytes.Buffer
	msg.Write(encodeBERInt(snmpVer3))
	msg.Write(wrapBERTLV(berTagSequence, hdr.Bytes()))
	msg.Write(encodeBEROctetString(usmSeq))
	if encrypted {
		msg.Write(encodeBEROctetString(msgData))
	} else {
		msg.Write(msgData)
	}
	return wrapBERTLV(berTagSequence, msg.Bytes())
}

type berTLV struct {
	tag      byte
	val      []byte
	valStart int // offset of val relative to input slice
	nextOff  int // offset immediately after this TLV
}

func readBERTLV(data []byte, off int) (berTLV, error) {
	if off >= len(data) {
		return berTLV{}, errors.New("truncated BER TLV")
	}
	tag := data[off]
	off++
	if off >= len(data) {
		return berTLV{}, errors.New("truncated BER length")
	}
	firstLen := data[off]
	off++
	var length int
	if firstLen&0x80 == 0 {
		length = int(firstLen)
	} else {
		numBytes := int(firstLen & 0x7f)
		if numBytes == 0 || numBytes > 4 || off+numBytes > len(data) {
			return berTLV{}, errors.New("invalid BER multi-byte length")
		}
		for i := 0; i < numBytes; i++ {
			length = (length << 8) | int(data[off+i])
		}
		off += numBytes
	}
	if length < 0 || off+length > len(data) {
		return berTLV{}, errors.New("BER length exceeds packet bounds")
	}
	return berTLV{
		tag:      tag,
		val:      data[off : off+length],
		valStart: off,
		nextOff:  off + length,
	}, nil
}

func findUSMAuthParamOffset(usmSeq []byte) (int, error) {
	seq, err := readBERTLV(usmSeq, 0)
	if err != nil || seq.tag != berTagSequence {
		return 0, errors.New("invalid USM sequence")
	}
	off := seq.valStart
	// Skip engineID(0), boots(1), time(2), user(3); field 4 is authParams.
	for i := 0; i < 4; i++ {
		item, err := readBERTLV(usmSeq, off)
		if err != nil {
			return 0, err
		}
		off = item.nextOff
	}
	authTLV, err := readBERTLV(usmSeq, off)
	if err != nil {
		return 0, err
	}
	return authTLV.valStart, nil
}

func decodeBERInt(raw []byte) int64 {
	if len(raw) == 0 {
		return 0
	}
	var v int64
	if raw[0]&0x80 != 0 {
		v = -1
	}
	for _, b := range raw {
		v = (v << 8) | int64(b)
	}
	return v
}

func decodeBERUint(raw []byte) uint64 {
	var v uint64
	for _, b := range raw {
		v = (v << 8) | uint64(b)
	}
	return v
}

func decodeBEROID(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var parts []string
	first := int(raw[0])
	parts = append(parts, strconv.Itoa(first/40), strconv.Itoa(first%40))
	var cur uint64
	for i := 1; i < len(raw); i++ {
		b := raw[i]
		cur = (cur << 7) | uint64(b&0x7f)
		if b&0x80 == 0 {
			parts = append(parts, strconv.FormatUint(cur, 10))
			cur = 0
		}
	}
	return strings.Join(parts, ".")
}

type decodedPDU struct {
	tag       byte
	requestID int32
	errStatus int32
	errIndex  int32
	varbinds  []snmpVarBind
}

func decodePDU(tlv berTLV) (decodedPDU, error) {
	reqTLV, err := readBERTLV(tlv.val, 0)
	if err != nil {
		return decodedPDU{}, err
	}
	errTLV, err := readBERTLV(tlv.val, reqTLV.nextOff)
	if err != nil {
		return decodedPDU{}, err
	}
	idxTLV, err := readBERTLV(tlv.val, errTLV.nextOff)
	if err != nil {
		return decodedPDU{}, err
	}
	vbSeq, err := readBERTLV(tlv.val, idxTLV.nextOff)
	if err != nil || vbSeq.tag != berTagSequence {
		return decodedPDU{}, errors.New("missing varbind list")
	}

	var vbs []snmpVarBind
	off := 0
	for off < len(vbSeq.val) {
		item, err := readBERTLV(vbSeq.val, off)
		if err != nil || item.tag != berTagSequence {
			return decodedPDU{}, errors.New("malformed varbind entry")
		}
		off = item.nextOff
		oidTLV, err := readBERTLV(item.val, 0)
		if err != nil || oidTLV.tag != berTagOID {
			return decodedPDU{}, errors.New("malformed varbind OID")
		}
		valTLV, err := readBERTLV(item.val, oidTLV.nextOff)
		if err != nil {
			return decodedPDU{}, errors.New("malformed varbind value")
		}
		vb := snmpVarBind{
			OID:   decodeBEROID(oidTLV.val),
			Tag:   valTLV.tag,
			Raw:   append([]byte(nil), valTLV.val...),
			Bytes: append([]byte(nil), valTLV.val...),
		}
		switch valTLV.tag {
		case berTagInteger:
			vb.Int = decodeBERInt(valTLV.val)
			if vb.Int >= 0 {
				vb.Uint = uint64(vb.Int)
			}
		case berTagCounter32, berTagGauge32, berTagTimeTicks, berTagCounter64:
			vb.Uint = decodeBERUint(valTLV.val)
			vb.Int = int64(vb.Uint)
		case berTagOctetString, berTagOpaque:
			vb.Str = string(valTLV.val)
		case berTagOID:
			vb.Str = decodeBEROID(valTLV.val)
		case berTagIPAddress:
			if len(valTLV.val) == 4 {
				vb.Str = net.IP(valTLV.val).String()
			}
		}
		vbs = append(vbs, vb)
	}

	return decodedPDU{
		tag:       tlv.tag,
		requestID: int32(decodeBERInt(reqTLV.val)),
		errStatus: int32(decodeBERInt(errTLV.val)),
		errIndex:  int32(decodeBERInt(idxTLV.val)),
		varbinds:  vbs,
	}, nil
}

func decodeSNMPv2cMessage(raw []byte) (string, decodedPDU, error) {
	outer, err := readBERTLV(raw, 0)
	if err != nil || outer.tag != berTagSequence {
		return "", decodedPDU{}, errors.New("invalid SNMPv2c packet")
	}
	verTLV, err := readBERTLV(outer.val, 0)
	if err != nil {
		return "", decodedPDU{}, err
	}
	if decodeBERInt(verTLV.val) != snmpVer2c {
		return "", decodedPDU{}, fmt.Errorf("unexpected SNMP version %d", decodeBERInt(verTLV.val))
	}
	commTLV, err := readBERTLV(outer.val, verTLV.nextOff)
	if err != nil {
		return "", decodedPDU{}, err
	}
	pduTLV, err := readBERTLV(outer.val, commTLV.nextOff)
	if err != nil {
		return "", decodedPDU{}, err
	}
	pdu, err := decodePDU(pduTLV)
	return string(commTLV.val), pdu, err
}

type decodedV3Message struct {
	engineID    []byte
	engineBoots int64
	engineTime  int64
	flags       byte
	pdu         decodedPDU
}

func decodeSNMPv3Message(raw []byte, authKul []byte, authProto snmpAuthProto, privKul []byte, privProto snmpPrivProto) (decodedV3Message, error) {
	outer, err := readBERTLV(raw, 0)
	if err != nil || outer.tag != berTagSequence {
		return decodedV3Message{}, errors.New("invalid SNMPv3 packet")
	}
	verTLV, err := readBERTLV(outer.val, 0)
	if err != nil || decodeBERInt(verTLV.val) != snmpVer3 {
		return decodedV3Message{}, errors.New("not an SNMPv3 message")
	}
	hdrTLV, err := readBERTLV(outer.val, verTLV.nextOff)
	if err != nil || hdrTLV.tag != berTagSequence {
		return decodedV3Message{}, errors.New("invalid SNMPv3 header")
	}
	// Parse msgFlags from header: msgID, msgMaxSize, msgFlags, msgSecurityModel.
	f1, err := readBERTLV(hdrTLV.val, 0)
	if err != nil {
		return decodedV3Message{}, err
	}
	f2, err := readBERTLV(hdrTLV.val, f1.nextOff)
	if err != nil {
		return decodedV3Message{}, err
	}
	flagsTLV, err := readBERTLV(hdrTLV.val, f2.nextOff)
	if err != nil || len(flagsTLV.val) == 0 {
		return decodedV3Message{}, errors.New("missing SNMPv3 msgFlags")
	}
	flags := flagsTLV.val[0]

	secOctetTLV, err := readBERTLV(outer.val, hdrTLV.nextOff)
	if err != nil || secOctetTLV.tag != berTagOctetString {
		return decodedV3Message{}, errors.New("invalid USM security parameters")
	}
	usmSeq, err := readBERTLV(secOctetTLV.val, 0)
	if err != nil || usmSeq.tag != berTagSequence {
		return decodedV3Message{}, errors.New("invalid USM sequence")
	}
	engIDTLV, err := readBERTLV(usmSeq.val, 0)
	if err != nil {
		return decodedV3Message{}, err
	}
	bootsTLV, err := readBERTLV(usmSeq.val, engIDTLV.nextOff)
	if err != nil {
		return decodedV3Message{}, err
	}
	timeTLV, err := readBERTLV(usmSeq.val, bootsTLV.nextOff)
	if err != nil {
		return decodedV3Message{}, err
	}
	userTLV, err := readBERTLV(usmSeq.val, timeTLV.nextOff)
	if err != nil {
		return decodedV3Message{}, err
	}
	authParamTLV, err := readBERTLV(usmSeq.val, userTLV.nextOff)
	if err != nil {
		return decodedV3Message{}, err
	}
	privParamTLV, err := readBERTLV(usmSeq.val, authParamTLV.nextOff)
	if err != nil {
		return decodedV3Message{}, err
	}

	boots := decodeBERInt(bootsTLV.val)
	engTime := decodeBERInt(timeTLV.val)

	// Verify response HMAC whenever the response carries the auth flag and we have authKul.
	if flags&0x01 != 0 && len(authKul) > 0 && authProto != snmpAuthNone {
		wantLen := authMACLen(authProto)
		if len(authParamTLV.val) != wantLen {
			return decodedV3Message{}, fmt.Errorf("snmpv3 unexpected auth digest length %d (want %d)", len(authParamTLV.val), wantLen)
		}
		absAuthStart := outer.valStart + secOctetTLV.valStart + usmSeq.valStart + authParamTLV.valStart
		msgCopy := append([]byte(nil), raw[:outer.nextOff]...)
		clear(msgCopy[absAuthStart : absAuthStart+wantLen])
		expectedMAC, err := computeSNMPHMAC(authProto, authKul, msgCopy)
		if err != nil {
			return decodedV3Message{}, err
		}
		if !hmac.Equal(authParamTLV.val, expectedMAC) {
			return decodedV3Message{}, errors.New("snmpv3 response HMAC verification failed (check auth protocol/passphrase)")
		}
	}

	msgDataTLV, err := readBERTLV(outer.val, secOctetTLV.nextOff)
	if err != nil {
		return decodedV3Message{}, errors.New("missing SNMPv3 msgData")
	}
	var scopedBytes []byte
	if flags&0x02 != 0 {
		if msgDataTLV.tag != berTagOctetString {
			return decodedV3Message{}, errors.New("expected encrypted OCTET STRING for priv msgData")
		}
		if len(privKul) == 0 || privProto == snmpPrivNone {
			return decodedV3Message{}, errors.New("received encrypted SNMPv3 response without privacy key")
		}
		scopedBytes, err = decryptSNMPPriv(privProto, privKul, uint32(boots), uint32(engTime), privParamTLV.val, msgDataTLV.val)
		if err != nil {
			return decodedV3Message{}, fmt.Errorf("snmpv3 decrypt response: %w", err)
		}
	} else {
		scopedBytes = outer.val[secOctetTLV.nextOff:msgDataTLV.nextOff]
	}

	scopedSeq, err := readBERTLV(scopedBytes, 0)
	if err != nil || scopedSeq.tag != berTagSequence {
		return decodedV3Message{}, errors.New("failed to decode ScopedPDU (check privacy protocol/passphrase)")
	}
	ctxEngTLV, err := readBERTLV(scopedSeq.val, 0)
	if err != nil {
		return decodedV3Message{}, err
	}
	ctxNameTLV, err := readBERTLV(scopedSeq.val, ctxEngTLV.nextOff)
	if err != nil {
		return decodedV3Message{}, err
	}
	pduTLV, err := readBERTLV(scopedSeq.val, ctxNameTLV.nextOff)
	if err != nil {
		return decodedV3Message{}, err
	}
	pdu, err := decodePDU(pduTLV)
	if err != nil {
		return decodedV3Message{}, err
	}

	return decodedV3Message{
		engineID:    append([]byte(nil), engIDTLV.val...),
		engineBoots: boots,
		engineTime:  engTime,
		flags:       flags,
		pdu:         pdu,
	}, nil
}

func compareOID(a, b string) int {
	pa := strings.Split(strings.TrimPrefix(a, "."), ".")
	pb := strings.Split(strings.TrimPrefix(b, "."), ".")
	n := min(len(pa), len(pb))
	for i := 0; i < n; i++ {
		va, _ := strconv.ParseUint(pa[i], 10, 64)
		vb, _ := strconv.ParseUint(pb[i], 10, 64)
		if va < vb {
			return -1
		}
		if va > vb {
			return 1
		}
	}
	if len(pa) < len(pb) {
		return -1
	}
	if len(pa) > len(pb) {
		return 1
	}
	return 0
}
