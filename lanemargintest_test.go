// Copyright 2023 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package lanemargintest

import (
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	lmtpb "lmt_go.proto"
	pci "pciutils"
)

func TestReadLinkMargin(t *testing.T) {
	want := &lmtpb.LinkMargin{
		LinkTarget: &lmtpb.PcieLinkTarget{
			UspVendorId:  proto.Uint32(0x1ae0),
			UspDeviceIds: []uint32{0x0060},
			UspBdfs:      []string{"0000:1a:00.0", "0000:39:00.0"},
		},
		TestSpecs: []*lmtpb.LinkMargin_TestSpec{
			{
				Receiver:   lmtpb.LinkMargin_R_USP_F6.Enum(),
				Aspect:     lmtpb.LinkMargin_M_TIMING.Enum(),
				Samples:    100,
				ErrorLimit: 4,
			},
		},
	}

	t.Run("pbtxt", func(t *testing.T) {
		content := `
link_target: {
	usp_vendor_id: 0x1ae0
	usp_device_ids: 0x0060
	usp_bdfs: ["0000:1a:00.0", "0000:39:00.0"]
}
test_specs: {
	receiver: R_USP_F6
	aspect: M_TIMING
	samples: 100
	error_limit: 4
}
`
		fn := filepath.Join(t.TempDir(), "test.pbtxt")
		if err := os.WriteFile(fn, []byte(content), 0644); err != nil {
			t.Fatalf("Failed to write test file: %v", err)
		}
		got, err := ReadLinkMargin(fn, false)
		if err != nil {
			t.Errorf("ReadLinkMargin(%q, false) failed: %v", fn, err)
		}
		if !proto.Equal(got, want) {
			t.Errorf("ReadLinkMargin(%q, false) = %v, want %v", fn, got, want)
		}
	})

	t.Run("json", func(t *testing.T) {
		content := `{
  "link_target": {
    "usp_vendor_id": 6880,
    "usp_device_ids": [96],
    "usp_bdfs": ["0000:1a:00.0", "0000:39:00.0"]
  },
  "test_specs": [
    {
      "receiver": "R_USP_F6",
      "aspect": "M_TIMING",
      "samples": 100,
      "error_limit": 4
    }
  ]
}`
		fn := filepath.Join(t.TempDir(), "test.json")
		if err := os.WriteFile(fn, []byte(content), 0644); err != nil {
			t.Fatalf("Failed to write test file: %v", err)
		}
		got, err := ReadLinkMargin(fn, true)
		if err != nil {
			t.Errorf("ReadLinkMargin(%q, true) failed: %v", fn, err)
		}
		if !proto.Equal(got, want) {
			t.Errorf("ReadLinkMargin(%q, true) = %v, want %v", fn, got, want)
		}
	})
}

func TestReadLinkMarginErrors(t *testing.T) {
	t.Run("FileNotFound", func(t *testing.T) {
		_, err := ReadLinkMargin(filepath.Join(t.TempDir(), "nonexistent.pbtxt"), false)
		if err == nil {
			t.Errorf("ReadLinkMargin() for nonexistent file succeeded, want error")
		}
	})

	t.Run("MalformedPbtxt", func(t *testing.T) {
		fn := filepath.Join(t.TempDir(), "malformed.pbtxt")
		if err := os.WriteFile(fn, []byte(`test_specs: { samples: 10a }`), 0644); err != nil {
			t.Fatalf("Failed to write test file: %v", err)
		}
		if _, err := ReadLinkMargin(fn, false); err == nil {
			t.Errorf("ReadLinkMargin(%q, false) succeeded with malformed content, want error", fn)
		}
	})

	t.Run("MalformedJSON", func(t *testing.T) {
		fn := filepath.Join(t.TempDir(), "malformed.json")
		if err := os.WriteFile(fn, []byte(`{"test_specs": [}`), 0644); err != nil {
			t.Fatalf("Failed to write test file: %v", err)
		}
		if _, err := ReadLinkMargin(fn, true); err == nil {
			t.Errorf("ReadLinkMargin(%q, true) succeeded with malformed content, want error", fn)
		}
	})

	// The removed link filters must fail to parse rather than be silently
	// dropped, which could select more links.
	for field, content := range map[string]string{
		"vendor_id":     `vendor_id: 0x1ae0`,
		"device_id":     `device_id: 0x0075`,
		"bdf":           `bdf: "0000:16:00.0"`,
		"usp_device_id": `link_target: { usp_device_id: 0x0075 }`,
		"dsp_device_id": `link_target: { dsp_device_id: 0x352a }`,
	} {
		t.Run("RemovedPbtxtField_"+field, func(t *testing.T) {
			fn := filepath.Join(t.TempDir(), "legacy.pbtxt")
			if err := os.WriteFile(fn, []byte(content), 0644); err != nil {
				t.Fatalf("Failed to write test file: %v", err)
			}
			if got, err := ReadLinkMargin(fn, false); err == nil {
				t.Errorf("ReadLinkMargin(pbtxt) with %q = %v, want error", content, got)
			}
		})
	}
	for field, content := range map[string]string{
		"vendor_id":     `{"vendor_id": 6880}`,
		"device_id":     `{"device_id": 117}`,
		"bdf":           `{"bdf": ["0000:16:00.0"]}`,
		"usp_device_id": `{"link_target": {"usp_device_id": 117}}`,
		"dsp_device_id": `{"link_target": {"dsp_device_id": 13610}}`,
	} {
		t.Run("RemovedJSONField_"+field, func(t *testing.T) {
			fn := filepath.Join(t.TempDir(), "legacy.json")
			if err := os.WriteFile(fn, []byte(content), 0644); err != nil {
				t.Fatalf("Failed to write test file: %v", err)
			}
			if got, err := ReadLinkMargin(fn, true); err == nil {
				t.Errorf("ReadLinkMargin(json) with %q = %v, want error", content, got)
			}
		})
	}
}

func TestMatchID(t *testing.T) {
	testCases := []struct {
		name string
		want *uint32
		got  uint16
		ok   bool
	}{
		{name: "unset is a wildcard", want: nil, got: 0x1ae0, ok: true},
		{name: "match", want: proto.Uint32(0x1ae0), got: 0x1ae0, ok: true},
		{name: "mismatch", want: proto.Uint32(0x8086), got: 0x1ae0, ok: false},
		{name: "set to zero matches only zero", want: proto.Uint32(0), got: 0x1ae0, ok: false},
		{name: "out of 16-bit range never matches", want: proto.Uint32(0x11ae0), got: 0x1ae0, ok: false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchID(tc.want, tc.got); got != tc.ok {
				t.Errorf("matchID(%v, %#x) = %v, want %v", tc.want, tc.got, got, tc.ok)
			}
		})
	}
}

func TestMatchIDs(t *testing.T) {
	testCases := []struct {
		name string
		want []uint32
		got  uint16
		ok   bool
	}{
		{name: "nil slice is a wildcard", want: nil, got: 0x1ae0, ok: true},
		{name: "empty slice is a wildcard", want: []uint32{}, got: 0x1ae0, ok: true},
		{name: "single match", want: []uint32{0x1ae0}, got: 0x1ae0, ok: true},
		{name: "any entry matches", want: []uint32{0x8086, 0x1ae0}, got: 0x1ae0, ok: true},
		{name: "mismatch", want: []uint32{0x8086, 0x1000}, got: 0x1ae0, ok: false},
		{name: "out of 16-bit range never matches", want: []uint32{0x11ae0}, got: 0x1ae0, ok: false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchIDs(tc.want, tc.got); got != tc.ok {
				t.Errorf("matchIDs(%v, %#x) = %v, want %v", tc.want, tc.got, got, tc.ok)
			}
		})
	}
}

func TestMatchLinkTarget(t *testing.T) {
	// An example link: an endpoint USP 1ae0:0075 behind a CPU root port DSP
	// 8086:352a at 0000:15:01.0.
	usp := pci.PCIDevInfo{VendorID: 0x1ae0, DeviceID: 0x0075}
	dsp := pci.PCIDevInfo{VendorID: 0x8086, DeviceID: 0x352a, Bus: 0x15, Dev: 1}
	testCases := []struct {
		name   string
		target *lmtpb.PcieLinkTarget
		want   bool
	}{
		{
			name:   "no link target matches any link",
			target: nil,
			want:   true,
		},
		{
			name:   "empty link target matches any link",
			target: &lmtpb.PcieLinkTarget{},
			want:   true,
		},
		{
			name: "usp only matches",
			target: &lmtpb.PcieLinkTarget{
				UspVendorId:  proto.Uint32(0x1ae0),
				UspDeviceIds: []uint32{0x0075},
			},
			want: true,
		},
		{
			name: "dsp only matches",
			target: &lmtpb.PcieLinkTarget{
				DspVendorId:  proto.Uint32(0x8086),
				DspDeviceIds: []uint32{0x352a},
			},
			want: true,
		},
		{
			name: "usp_device_ids and dsp_device_ids match",
			target: &lmtpb.PcieLinkTarget{
				UspVendorId:  proto.Uint32(0x1ae0),
				UspDeviceIds: []uint32{0x0074, 0x0075},
				DspVendorId:  proto.Uint32(0x8086),
				DspDeviceIds: []uint32{0x352a, 0x352c, 0x352d},
			},
			want: true,
		},
		{
			name: "usp_device_ids mismatches",
			target: &lmtpb.PcieLinkTarget{
				UspVendorId:  proto.Uint32(0x1ae0),
				UspDeviceIds: []uint32{0x0074, 0x0076},
				DspVendorId:  proto.Uint32(0x8086),
				DspDeviceIds: []uint32{0x352a, 0x352c},
			},
			want: false,
		},
		{
			name: "dsp_device_ids mismatches",
			target: &lmtpb.PcieLinkTarget{
				UspVendorId:  proto.Uint32(0x1ae0),
				UspDeviceIds: []uint32{0x0075},
				DspVendorId:  proto.Uint32(0x8086),
				DspDeviceIds: []uint32{0x352c, 0x352d},
			},
			want: false,
		},
		{
			name: "vendor only wildcard matches both ends",
			target: &lmtpb.PcieLinkTarget{
				UspVendorId: proto.Uint32(0x1ae0),
				DspVendorId: proto.Uint32(0x8086),
			},
			want: true,
		},
		{
			name: "usp mismatches",
			target: &lmtpb.PcieLinkTarget{
				UspVendorId:  proto.Uint32(0x1ae0),
				UspDeviceIds: []uint32{0x0076},
				DspVendorId:  proto.Uint32(0x8086),
				DspDeviceIds: []uint32{0x352a},
			},
			want: false,
		},
		{
			name: "dsp mismatches",
			target: &lmtpb.PcieLinkTarget{
				UspVendorId:  proto.Uint32(0x1ae0),
				UspDeviceIds: []uint32{0x0075},
				DspVendorId:  proto.Uint32(0x1ae0),
				DspDeviceIds: []uint32{0x0075},
			},
			want: false,
		},
		{
			name: "both ends mismatch",
			target: &lmtpb.PcieLinkTarget{
				UspVendorId: proto.Uint32(0x1000),
				DspVendorId: proto.Uint32(0x1000),
			},
			want: false,
		},
		{
			name: "field set to zero is not a wildcard",
			target: &lmtpb.PcieLinkTarget{
				UspVendorId: proto.Uint32(0x1ae0),
				DspVendorId: proto.Uint32(0),
			},
			want: false,
		},
		{
			name: "dsp bdf and ids match",
			target: &lmtpb.PcieLinkTarget{
				UspVendorId: proto.Uint32(0x1ae0),
				DspVendorId: proto.Uint32(0x8086),
				DspBdfs:     []string{"0000:37:01.0", "0000:15:01.0"},
			},
			want: true,
		},
		{
			name: "dsp ids match but dsp bdf mismatches",
			target: &lmtpb.PcieLinkTarget{
				DspVendorId:  proto.Uint32(0x8086),
				DspDeviceIds: []uint32{0x352a},
				DspBdfs:      []string{"0000:37:01.0"},
			},
			want: false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchLinkTarget(usp, dsp, tc.target); got != tc.want {
				t.Errorf("matchLinkTarget(%v, %v, %v) = %v, want %v", usp, dsp, tc.target, got, tc.want)
			}
		})
	}
}

func TestMatchBDF(t *testing.T) {
	dev := pci.PCIDevInfo{Domain: 0, Bus: 0xb8, Dev: 0, Func: 0}
	testCases := []struct {
		name string
		bdfs []string
		want bool
	}{
		{name: "empty list is a wildcard", bdfs: nil, want: true},
		{name: "exact match", bdfs: []string{"0000:b8:00.0"}, want: true},
		{name: "upper case hex matches", bdfs: []string{"0000:B8:00.0"}, want: true},
		{name: "any entry matches", bdfs: []string{"0000:16:00.0", "0000:b8:00.0"}, want: true},
		{name: "different bus", bdfs: []string{"0000:98:00.0"}, want: false},
		{name: "different domain", bdfs: []string{"0001:b8:00.0"}, want: false},
		{name: "different function", bdfs: []string{"0000:b8:00.1"}, want: false},
		{name: "malformed entry never matches", bdfs: []string{"b8:00.0"}, want: false},
		{name: "malformed entry is skipped", bdfs: []string{"b8:00.0", "0000:b8:00.0"}, want: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchBDF(tc.bdfs, dev); got != tc.want {
				t.Errorf("matchBDF(%q, %v) = %v, want %v", tc.bdfs, dev, got, tc.want)
			}
		})
	}
}

func TestValidateLinkTarget(t *testing.T) {
	testCases := []struct {
		name    string
		target  *lmtpb.PcieLinkTarget
		wantErr bool
	}{
		{name: "nil target", target: nil, wantErr: true},
		{name: "empty target", target: &lmtpb.PcieLinkTarget{}, wantErr: true},
		{name: "all_links false", target: &lmtpb.PcieLinkTarget{AllLinks: proto.Bool(false)}, wantErr: true},
		{name: "all_links true", target: &lmtpb.PcieLinkTarget{AllLinks: proto.Bool(true)}},
		{name: "usp_vendor_id only", target: &lmtpb.PcieLinkTarget{UspVendorId: proto.Uint32(0x1ae0)}},
		{name: "usp_device_ids only", target: &lmtpb.PcieLinkTarget{UspDeviceIds: []uint32{0x0074, 0x0075}}},
		{name: "usp_bdfs only", target: &lmtpb.PcieLinkTarget{UspBdfs: []string{"0000:16:00.0"}}},
		{name: "dsp_vendor_id only", target: &lmtpb.PcieLinkTarget{DspVendorId: proto.Uint32(0x8086)}},
		{name: "dsp_device_ids only", target: &lmtpb.PcieLinkTarget{DspDeviceIds: []uint32{0x352a, 0x352c}}},
		{name: "dsp_bdfs only", target: &lmtpb.PcieLinkTarget{DspBdfs: []string{"0000:15:01.0"}}},
		{name: "usp_vendor_id zero is a filter", target: &lmtpb.PcieLinkTarget{UspVendorId: proto.Uint32(0)}},
		{
			name:    "zero in usp_device_ids rejected",
			target:  &lmtpb.PcieLinkTarget{UspDeviceIds: []uint32{0x0075, 0}},
			wantErr: true,
		},
		{
			name:    "zero in dsp_device_ids rejected",
			target:  &lmtpb.PcieLinkTarget{DspDeviceIds: []uint32{0, 0x352a}},
			wantErr: true,
		},
		{
			name: "valid bdfs",
			target: &lmtpb.PcieLinkTarget{
				UspBdfs: []string{"0000:16:00.0", "10000:e1:00.0"},
				DspBdfs: []string{"0000:15:01.0"},
			},
		},
		{
			name:    "usp bdf without domain",
			target:  &lmtpb.PcieLinkTarget{UspBdfs: []string{"0000:16:00.0", "16:00.0"}},
			wantErr: true,
		},
		{
			name:    "dsp bdf without function",
			target:  &lmtpb.PcieLinkTarget{DspBdfs: []string{"0000:15:01"}},
			wantErr: true,
		},
		{
			name:    "bus number only",
			target:  &lmtpb.PcieLinkTarget{UspBdfs: []string{"16"}},
			wantErr: true,
		},
		{
			name:    "all_links true with malformed bdf",
			target:  &lmtpb.PcieLinkTarget{AllLinks: proto.Bool(true), DspBdfs: []string{"15:01.0"}},
			wantErr: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateLinkTarget(tc.target)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Errorf("validateLinkTarget(%v) = %v, want error: %v", tc.target, err, tc.wantErr)
			}
		})
	}
}

func TestMarginLinksRejectsMalformedBDF(t *testing.T) {
	oldPciScanDevices := pciScanDevices
	defer func() { pciScanDevices = oldPciScanDevices }()
	pciScanDevices = func() pci.Dev {
		t.Error("MarginLinks() scanned the PCI devices despite a malformed BDF")
		return pci.Dev{}
	}
	cfg := &lmtpb.LinkMargin{
		LinkTarget: &lmtpb.PcieLinkTarget{DspBdfs: []string{"15:01.0"}},
	}
	err := MarginLinks(cfg)
	if err == nil || !strings.Contains(err.Error(), "malformed BDF") {
		t.Errorf("MarginLinks(%v) = %v, want a malformed BDF error", cfg, err)
	}
}

func TestMarginLinksRejectsEmptyLinkTarget(t *testing.T) {
	oldPciScanDevices := pciScanDevices
	defer func() { pciScanDevices = oldPciScanDevices }()
	pciScanDevices = func() pci.Dev {
		t.Error("MarginLinks() scanned the PCI devices despite an empty link_target")
		return pci.Dev{}
	}
	for name, cfg := range map[string]*lmtpb.LinkMargin{
		"no link_target":    {},
		"empty link_target": {LinkTarget: &lmtpb.PcieLinkTarget{}},
		"all_links false":   {LinkTarget: &lmtpb.PcieLinkTarget{AllLinks: proto.Bool(false)}},
	} {
		t.Run(name, func(t *testing.T) {
			err := MarginLinks(cfg)
			if err == nil || !strings.Contains(err.Error(), "all_links") {
				t.Errorf("MarginLinks(%v) = %v, want an error about the missing filter and all_links", cfg, err)
			}
		})
	}
}

func TestOverrideUSPBDFs(t *testing.T) {
	spec := func() *lmtpb.LinkMargin {
		return &lmtpb.LinkMargin{
			LinkTarget: &lmtpb.PcieLinkTarget{UspBdfs: []string{"0000:16:00.0"}},
		}
	}
	overridden := func(bdfs ...string) *lmtpb.LinkMargin {
		return &lmtpb.LinkMargin{LinkTarget: &lmtpb.PcieLinkTarget{UspBdfs: bdfs}}
	}
	testCases := []struct {
		name    string
		cfg     *lmtpb.LinkMargin
		bdfs    []string
		want    *lmtpb.LinkMargin
		wantErr string // A substring of the error; empty means no error.
	}{
		{
			name: "creates the link target",
			cfg:  &lmtpb.LinkMargin{Message: proto.String("info")},
			bdfs: []string{"0000:38:00.0"},
			want: &lmtpb.LinkMargin{
				Message:    proto.String("info"),
				LinkTarget: &lmtpb.PcieLinkTarget{UspBdfs: []string{"0000:38:00.0"}},
			},
		},
		{
			name: "replaces only the usp bdfs of the link target",
			cfg: &lmtpb.LinkMargin{
				LinkTarget: &lmtpb.PcieLinkTarget{
					UspVendorId: proto.Uint32(0x1ae0),
					UspBdfs:     []string{"0000:16:00.0"},
					DspBdfs:     []string{"0000:37:01.0"},
				},
			},
			bdfs: []string{"0000:38:00.0"},
			want: &lmtpb.LinkMargin{
				LinkTarget: &lmtpb.PcieLinkTarget{
					UspVendorId: proto.Uint32(0x1ae0),
					UspBdfs:     []string{"0000:38:00.0"},
					DspBdfs:     []string{"0000:37:01.0"},
				},
			},
		},
		{
			name: "multiple bdfs",
			cfg:  spec(),
			bdfs: strings.Split("0000:38:00.0,10000:e1:00.0", ","),
			want: overridden("0000:38:00.0", "10000:e1:00.0"),
		},
		{
			name: "trailing comma",
			cfg:  spec(),
			bdfs: strings.Split("0000:38:00.0,", ","),
			want: overridden("0000:38:00.0"),
		},
		{
			name: "leading comma",
			cfg:  spec(),
			bdfs: strings.Split(",0000:38:00.0", ","),
			want: overridden("0000:38:00.0"),
		},
		{
			name: "whitespace around entries",
			cfg:  spec(),
			bdfs: strings.Split("0000:38:00.0, 0000:b8:00.0 ,\t", ","),
			want: overridden("0000:38:00.0", "0000:b8:00.0"),
		},
		{
			name: "uppercase hex",
			cfg:  spec(),
			bdfs: []string{"0000:B8:00.0"},
			want: overridden("0000:B8:00.0"),
		},
		{
			name:    "empty input",
			cfg:     spec(),
			bdfs:    strings.Split("", ","),
			want:    spec(),
			wantErr: "no valid USP BDF given",
		},
		{
			name:    "all blank entries",
			cfg:     spec(),
			bdfs:    strings.Split(" , ,", ","),
			want:    spec(),
			wantErr: "no valid USP BDF given",
		},
		{
			name:    "nil bdfs",
			cfg:     spec(),
			want:    spec(),
			wantErr: "no valid USP BDF given",
		},
		{
			name:    "malformed entry",
			cfg:     spec(),
			bdfs:    []string{"0000:38:00.0", "zz"},
			want:    spec(),
			wantErr: "malformed USP BDF",
		},
		{
			name:    "bus number only",
			cfg:     spec(),
			bdfs:    []string{"38"},
			want:    spec(),
			wantErr: "malformed USP BDF",
		},
		{
			name:    "bus out of range",
			cfg:     spec(),
			bdfs:    []string{"0000:100:00.0"},
			want:    spec(),
			wantErr: "malformed USP BDF",
		},
		{
			name:    "nil cfg",
			bdfs:    []string{"0000:38:00.0"},
			wantErr: "nil LinkMargin config",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := OverrideUSPBDFs(tc.cfg, tc.bdfs)
			if tc.wantErr == "" {
				if err != nil {
					t.Errorf("OverrideUSPBDFs(%q) = %v, want nil", tc.bdfs, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("OverrideUSPBDFs(%q) = %v, want an error containing %q", tc.bdfs, err, tc.wantErr)
			}
			if !proto.Equal(tc.cfg, tc.want) {
				t.Errorf("OverrideUSPBDFs(%q) cfg = %v, want %v", tc.bdfs, tc.cfg, tc.want)
			}
		})
	}
}

func TestOverrideUSPBDFsCopiesInput(t *testing.T) {
	cfg := &lmtpb.LinkMargin{}
	bdfs := []string{"0000:38:00.0"}
	if err := OverrideUSPBDFs(cfg, bdfs); err != nil {
		t.Fatalf("OverrideUSPBDFs(%q) = %v, want nil", bdfs, err)
	}
	bdfs[0] = "0000:b8:00.0"
	if got := cfg.GetLinkTarget().GetUspBdfs(); !slices.Equal(got, []string{"0000:38:00.0"}) {
		t.Errorf("UspBdfs = %q after changing the input, want [\"0000:38:00.0\"]", got)
	}
}

func TestValidateTestSpecs(t *testing.T) {
	testCases := []struct {
		name    string
		specs   []*lmtpb.LinkMargin_TestSpec
		wantErr string
	}{
		{"empty list", nil, ""},
		{"nil element", []*lmtpb.LinkMargin_TestSpec{nil}, ""},
		{"no eye_size", []*lmtpb.LinkMargin_TestSpec{{TargetOffset: proto.Uint32(4)}}, ""},
		{"eye_size zero", []*lmtpb.LinkMargin_TestSpec{{EyeSize: proto.Float32(0)}}, ""},
		{"eye_size positive", []*lmtpb.LinkMargin_TestSpec{{EyeSize: proto.Float32(0.4)}}, ""},
		{"negative eye_size", []*lmtpb.LinkMargin_TestSpec{{EyeSize: proto.Float32(-0.01)}}, "invalid eye_size"},
		{"NaN eye_size", []*lmtpb.LinkMargin_TestSpec{{EyeSize: proto.Float32(float32(math.NaN()))}}, "invalid eye_size"},
		{"positive Inf eye_size", []*lmtpb.LinkMargin_TestSpec{{EyeSize: proto.Float32(float32(math.Inf(1)))}}, "invalid eye_size"},
		{"negative Inf eye_size", []*lmtpb.LinkMargin_TestSpec{{EyeSize: proto.Float32(float32(math.Inf(-1)))}}, "invalid eye_size"},
		{"multi-spec index wrapping", []*lmtpb.LinkMargin_TestSpec{{EyeSize: proto.Float32(0.4)}, {EyeSize: proto.Float32(-0.1)}}, "test_specs[1]: invalid eye_size"},
		{"linear mode on retimer allowed", []*lmtpb.LinkMargin_TestSpec{{Receiver: lmtpb.LinkMargin_R_RTU_B2.Enum(), TargetOffset: proto.Uint32(4), SearchMode: lmtpb.LinkMargin_TestSpec_SEARCH_MODE_LINEAR.Enum()}}, ""},
		{"bounded_exp DSP until-fail valid", []*lmtpb.LinkMargin_TestSpec{{Receiver: lmtpb.LinkMargin_R_DSP_A1.Enum(), StartOffset: proto.Uint32(1), EyeSize: proto.Float32(0.2), SearchMode: lmtpb.LinkMargin_TestSpec_SEARCH_MODE_BOUNDED_EXP.Enum()}}, ""},
		{"bounded_exp USP until-fail valid", []*lmtpb.LinkMargin_TestSpec{{Receiver: lmtpb.LinkMargin_R_USP_F6.Enum(), StartOffset: proto.Uint32(1), SearchMode: lmtpb.LinkMargin_TestSpec_SEARCH_MODE_BOUNDED_EXP.Enum()}}, ""},
		{"unknown search_mode rejected", []*lmtpb.LinkMargin_TestSpec{{StartOffset: proto.Uint32(1), SearchMode: lmtpb.LinkMargin_TestSpec_SearchMode(99).Enum()}}, "unknown search_mode"},
		{"bounded_exp missing start_offset rejected", []*lmtpb.LinkMargin_TestSpec{{Receiver: lmtpb.LinkMargin_R_DSP_A1.Enum(), SearchMode: lmtpb.LinkMargin_TestSpec_SEARCH_MODE_BOUNDED_EXP.Enum()}}, "requires start_offset"},
		{"bounded_exp eye_size only rejected", []*lmtpb.LinkMargin_TestSpec{{Receiver: lmtpb.LinkMargin_R_DSP_A1.Enum(), EyeSize: proto.Float32(0.4), SearchMode: lmtpb.LinkMargin_TestSpec_SEARCH_MODE_BOUNDED_EXP.Enum()}}, "requires start_offset"},
		{"bounded_exp target_offset rejected", []*lmtpb.LinkMargin_TestSpec{{Receiver: lmtpb.LinkMargin_R_DSP_A1.Enum(), StartOffset: proto.Uint32(1), TargetOffset: proto.Uint32(10), SearchMode: lmtpb.LinkMargin_TestSpec_SEARCH_MODE_BOUNDED_EXP.Enum()}}, "cannot be used with target_offset"},
		{"bounded_exp R_RTU_B2 rejected", []*lmtpb.LinkMargin_TestSpec{{Receiver: lmtpb.LinkMargin_R_RTU_B2.Enum(), StartOffset: proto.Uint32(1), SearchMode: lmtpb.LinkMargin_TestSpec_SEARCH_MODE_BOUNDED_EXP.Enum()}}, "not supported on retimer"},
		{"bounded_exp R_RTD_C3 rejected", []*lmtpb.LinkMargin_TestSpec{{Receiver: lmtpb.LinkMargin_R_RTD_C3.Enum(), StartOffset: proto.Uint32(1), SearchMode: lmtpb.LinkMargin_TestSpec_SEARCH_MODE_BOUNDED_EXP.Enum()}}, "not supported on retimer"},
		{"bounded_exp R_RTU_D4 rejected", []*lmtpb.LinkMargin_TestSpec{{Receiver: lmtpb.LinkMargin_R_RTU_D4.Enum(), StartOffset: proto.Uint32(1), SearchMode: lmtpb.LinkMargin_TestSpec_SEARCH_MODE_BOUNDED_EXP.Enum()}}, "not supported on retimer"},
		{"bounded_exp R_RTD_E5 rejected", []*lmtpb.LinkMargin_TestSpec{{Receiver: lmtpb.LinkMargin_R_RTD_E5.Enum(), StartOffset: proto.Uint32(1), SearchMode: lmtpb.LinkMargin_TestSpec_SEARCH_MODE_BOUNDED_EXP.Enum()}}, "not supported on retimer"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateTestSpecs(tc.specs)
			if tc.wantErr == "" && err != nil {
				t.Errorf("validateTestSpecs() = %v, want nil", err)
			} else if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("validateTestSpecs() = %v, want error containing %q", err, tc.wantErr)
			}
		})
	}

	for _, tc := range []struct {
		name, content, wantErr string
		isJSON                 bool
	}{
		{"ReadLinkMargin pbtxt rejects invalid eye_size", `test_specs: { eye_size: -0.1 }`, "test_specs[0]: invalid eye_size", false},
		{"ReadLinkMargin JSON rejects invalid eye_size", `{"test_specs": [{"eye_size": -0.1}]}`, "test_specs[0]: invalid eye_size", true},
		{"ReadLinkMargin pbtxt rejects bounded_exp on retimer", `test_specs: { receiver: R_RTU_B2 start_offset: 1 search_mode: SEARCH_MODE_BOUNDED_EXP }`, "not supported on retimer", false},
		{"ReadLinkMargin JSON rejects bounded_exp with target_offset", `{"test_specs": [{"receiver": "R_DSP_A1", "start_offset": 1, "target_offset": 5, "search_mode": "SEARCH_MODE_BOUNDED_EXP"}]}`, "cannot be used with target_offset", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fn := filepath.Join(t.TempDir(), "spec")
			if err := os.WriteFile(fn, []byte(tc.content), 0644); err != nil {
				t.Fatalf("os.WriteFile() failed: %v", err)
			}
			if _, err := ReadLinkMargin(fn, tc.isJSON); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("ReadLinkMargin(isJSON=%t) = %v, want error containing %q", tc.isJSON, err, tc.wantErr)
			}
		})
	}

	t.Run("MarginLinks rejects invalid test_specs before PCI scan", func(t *testing.T) {
		oldScan := pciScanDevices
		t.Cleanup(func() { pciScanDevices = oldScan })
		pciScanDevices = func() pci.Dev {
			t.Error("MarginLinks() scanned PCI devices despite invalid test_specs")
			return pci.Dev{}
		}
		cfg := &lmtpb.LinkMargin{
			LinkTarget: &lmtpb.PcieLinkTarget{AllLinks: proto.Bool(true)},
			TestSpecs:  []*lmtpb.LinkMargin_TestSpec{{EyeSize: proto.Float32(-0.1)}},
		}
		if err := MarginLinks(cfg); err == nil || !strings.Contains(err.Error(), "invalid eye_size") {
			t.Errorf("MarginLinks() = %v, want invalid eye_size error", err)
		}
	})
}

func TestGetLinksSkipsUnlistedUSP(t *testing.T) {
	pci.Init()
	defer pci.Cleanup()
	devs := pci.ScanDevices()
	if !devs.Valid() {
		t.Skip("Skipping test: pci.ScanDevices() found no devices.")
	}
	// No real device has this BDF or these IDs, so every device must be skipped
	// before its DSP is looked up.
	for _, target := range []*lmtpb.PcieLinkTarget{
		{UspBdfs: []string{"ffff:ff:1f.7"}},
		{UspVendorId: proto.Uint32(0xffff)},
		{UspDeviceIds: []uint32{0xffff}},
	} {
		cfg := &lmtpb.LinkMargin{LinkTarget: target}
		got, err := getLinks(devs, cfg)
		if len(got) != 0 || err != nil {
			t.Errorf("getLinks(%v) = (%v, %v), want ([], nil)", cfg, got, err)
		}
	}
}

func TestConvertToHTMLBoundedExp(t *testing.T) {
	orig := lmts
	t.Cleanup(func() { lmts = orig })
	bounded := &lmtpb.LinkMargin_TestSpec{StartOffset: proto.Uint32(1), SearchMode: lmtpb.LinkMargin_TestSpec_SEARCH_MODE_BOUNDED_EXP.Enum()}
	linear := &lmtpb.LinkMargin_TestSpec{StartOffset: proto.Uint32(1), SearchMode: lmtpb.LinkMargin_TestSpec_SEARCH_MODE_LINEAR.Enum()}
	for _, tc := range []struct {
		name string
		lm   *lmtpb.LinkMargin
		want bool
	}{
		{"linear omitted", &lmtpb.LinkMargin{TestSpecs: []*lmtpb.LinkMargin_TestSpec{linear}, ReceiverLanes: []*lmtpb.LinkMargin_Lane{{Receiver: lmtpb.LinkMargin_R_DSP_A1, Tspec: linear}}}, false},
		{"link test_specs bounded_exp", &lmtpb.LinkMargin{TestSpecs: []*lmtpb.LinkMargin_TestSpec{bounded}}, true},
		{"lane tspec bounded_exp", &lmtpb.LinkMargin{ReceiverLanes: []*lmtpb.LinkMargin_Lane{{Receiver: lmtpb.LinkMargin_R_DSP_A1, Tspec: bounded}}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lmts = &lmtpb.LinkMarginTest{LinkMargin: []*lmtpb.LinkMargin{tc.lm}}
			fn := filepath.Join(t.TempDir(), "report.html")
			ConvertToHTML(fn)
			raw, err := os.ReadFile(fn)
			if err != nil {
				t.Fatalf("os.ReadFile() failed: %v", err)
			}
			if got := strings.Contains(string(raw), "Bounded Exponential Search"); got != tc.want {
				t.Errorf("ConvertToHTML() contains Bounded Exponential Search = %t, want %t", got, tc.want)
			}
		})
	}
}
