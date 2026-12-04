package store

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"
)

func TestEncodeQRVersionsAndOTPAuth(t *testing.T) {
	// Empty and >213-byte payloads must fail cleanly.
	if _, err := EncodeQR(nil); err == nil {
		t.Fatal("expected error for empty payload")
	}
	if _, err := EncodeQR(bytes.Repeat([]byte("A"), 214)); err == nil {
		t.Fatal("expected error for >213-byte payload")
	}

	secret := "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP"
	otpURI := BuildOTPAuthURI("backplane", "grunclepug", secret)

	cases := []struct {
		name    string
		payload string
		wantVer int
	}{
		{"v1-short", "hello", 1},
		{"v2", strings.Repeat("a", 20), 2},
		{"v3", strings.Repeat("b", 35), 3},
		{"v4", strings.Repeat("c", 55), 4},
		{"v5", strings.Repeat("d", 75), 5},
		{"v6", strings.Repeat("e", 100), 6},
		{"v7", strings.Repeat("f", 118), 7},
		{"v8-otpauth", otpURI, 8},
		{"v8-long-otpauth", BuildOTPAuthURI("backplane", "administrator-long-name", secret), 8},
		{"v9-two-group-rs", strings.Repeat("y", 170), 9},
		{"v10-16bit-count", strings.Repeat("z", 213), 10},
	}

	qrencodeBin, _ := exec.LookPath("qrencode")

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			qr, err := EncodeQR([]byte(tc.payload))
			if err != nil {
				t.Fatalf("EncodeQR(%d bytes): %v", len(tc.payload), err)
			}
			if qr.Version != tc.wantVer {
				t.Fatalf("version = %d, want %d (len=%d)", qr.Version, tc.wantVer, len(tc.payload))
			}
			wantSize := 17 + 4*tc.wantVer
			if qr.Size != wantSize || len(qr.Modules) != wantSize*wantSize {
				t.Fatalf("size = %d (len=%d), want %d", qr.Size, len(qr.Modules), wantSize)
			}
			// Verify top-left finder center and corners.
			if !qr.At(0, 0) || !qr.At(6, 0) || !qr.At(3, 3) || qr.At(1, 1) || qr.At(7, 0) {
				t.Fatal("top-left finder pattern invalid")
			}
			// Verify fixed dark module.
			if !qr.At(8, qr.Size-8) {
				t.Fatal("fixed dark module missing")
			}

			dim, path := qr.SVGPath(4)
			if dim != qr.Size+8 {
				t.Fatalf("SVGPath dim = %d, want %d", dim, qr.Size+8)
			}
			if !strings.HasPrefix(path, "M") || !strings.HasSuffix(path, "z") {
				t.Fatalf("unexpected SVGPath format: %q", path[:min(32, len(path))])
			}

			// Cross-check bit-for-bit against reference libqrencode if installed.
			if qrencodeBin != "" {
				verifyAgainstQrencode(t, qrencodeBin, tc.payload, qr)
			}
		})
	}
}

func verifyAgainstQrencode(t *testing.T, bin, payload string, got QRCode) {
	t.Helper()
	cmd := exec.Command(bin, "-8", "-l", "M", "-m", "0", "-t", "ASCII")
	cmd.Stdin = strings.NewReader(payload)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("qrencode failed: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) != got.Size {
		t.Fatalf("qrencode size = %d, got.Size = %d", len(lines), got.Size)
	}
	ref := make([]bool, got.Size*got.Size)
	for y, line := range lines {
		if len(line) != got.Size*2 {
			t.Fatalf("qrencode row %d len = %d, want %d", y, len(line), got.Size*2)
		}
		for x := 0; x < got.Size; x++ {
			ref[y*got.Size+x] = line[x*2] == '#'
		}
	}

	// Read the mask ID chosen by qrencode from format bits (top-left vertical strip bits 0..5, 7, 8..14),
	// then render our encoder with that exact mask and assert 100% bit-for-bit equality across every module!
	var fmtBits int
	for i := 0; i <= 5; i++ {
		if ref[i*got.Size+8] {
			fmtBits |= 1 << i
		}
	}
	if ref[7*got.Size+8] {
		fmtBits |= 1 << 6
	}
	if ref[8*got.Size+8] {
		fmtBits |= 1 << 7
	}
	if ref[8*got.Size+7] {
		fmtBits |= 1 << 8
	}
	for i := 9; i < 15; i++ {
		if ref[8*got.Size+(14-i)] {
			fmtBits |= 1 << i
		}
	}
	unmaskedFmt := fmtBits ^ 0x5412
	ecIndicator := (unmaskedFmt >> 13) & 0x3
	refMask := (unmaskedFmt >> 10) & 0x7
	if ecIndicator != 0 {
		t.Fatalf("unexpected qrencode EC indicator %d (want 0 for Level M)", ecIndicator)
	}

	spec := qrLevelMSpecs[got.Version-1]
	dataCW := qrEncodeDataCodewords([]byte(payload), spec)
	stream := qrInterleaveBlocks(dataCW, spec)
	cand := make([]bool, got.Size*got.Size)
	fnMask := make([]bool, got.Size*got.Size)
	qrDrawFunctionPatterns(cand, fnMask, spec, got.Size)
	qrPlaceDataBits(cand, fnMask, got.Size, stream)
	qrApplyMask(cand, fnMask, got.Size, refMask)
	qrDrawFormatBits(cand, got.Size, refMask)
	if spec.version >= 7 {
		qrDrawVersionBits(cand, got.Size, spec.version)
	}

	mismatches := 0
	for y := 0; y < got.Size; y++ {
		for x := 0; x < got.Size; x++ {
			if cand[y*got.Size+x] != ref[y*got.Size+x] {
				if mismatches < 10 {
					t.Errorf("module mismatch at (%d,%d): got=%v ref=%v (ver=%d mask=%d)", x, y, cand[y*got.Size+x], ref[y*got.Size+x], got.Version, refMask)
				}
				mismatches++
			}
		}
	}
	if mismatches > 0 {
		t.Fatalf("total %d module mismatches vs libqrencode (ver=%d mask=%d)", mismatches, got.Version, refMask)
	}
}
