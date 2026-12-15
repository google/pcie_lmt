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

package pciutils

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseBDF(t *testing.T) {
	testCases := []struct {
		name                 string
		in                   string
		domain, bus, dev, fn int
		wantErr              bool
	}{
		{name: "16-bit domain", in: "0000:15:01.0", domain: 0, bus: 0x15, dev: 1, fn: 0},
		{name: "non-zero function", in: "001a:ff:1f.7", domain: 0x1a, bus: 0xff, dev: 0x1f, fn: 7},
		{name: "domain wider than 16 bits, e.g. Intel VMD", in: "10000:e0:01.0", domain: 0x10000, bus: 0xe0, dev: 1, fn: 0},
		{name: "not a BDF", in: "pci0000:15", wantErr: true},
		{name: "missing function", in: "0000:15:01", wantErr: true},
		{name: "upper case", in: "0000:B8:00.0", domain: 0, bus: 0xb8, dev: 0, fn: 0},
		{name: "largest domain", in: "7fffffff:00:00.0", domain: 0x7fffffff, bus: 0, dev: 0, fn: 0},
		{name: "no domain", in: "16:00.0", wantErr: true},
		{name: "bus only", in: "16", wantErr: true},
		{name: "trailing garbage", in: "0000:16:00.0junk", wantErr: true},
		{name: "trailing space", in: "0000:16:00.0 ", wantErr: true},
		{name: "leading space", in: " 0000:16:00.0", wantErr: true},
		{name: "bus out of range", in: "0000:1ff:00.0", wantErr: true},
		{name: "device out of range", in: "0000:16:20.0", wantErr: true},
		{name: "function out of range", in: "0000:16:00.8", wantErr: true},
		{name: "negative domain", in: "-001:16:00.0", wantErr: true},
		{name: "domain out of range", in: "80000000:16:00.0", wantErr: true},
		{name: "domain too wide", in: "000000000:16:00.0", wantErr: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			domain, bus, dev, fn, err := ParseBDF(tc.in)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Fatalf("ParseBDF(%q) error = %v, want error: %v", tc.in, err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if domain != tc.domain || bus != tc.bus || dev != tc.dev || fn != tc.fn {
				t.Errorf("ParseBDF(%q) = (%#x, %#x, %#x, %d), want (%#x, %#x, %#x, %d)",
					tc.in, domain, bus, dev, fn, tc.domain, tc.bus, tc.dev, tc.fn)
			}
		})
	}
}

func TestGetDevInfoAndBDFString(t *testing.T) {
	raw := _Ctype_struct_pci_dev{
		vendor_id: 0x1ae0,
		device_id: 0x0075,
		domain:    0x10000,
		bus:       0xe1,
		dev:       2,
		_func:     3,
		hdrtype:   1,
	}
	dev := Dev{cptr: &raw}
	wantInfo := PCIDevInfo{
		VendorID: 0x1ae0,
		DeviceID: 0x0075,
		Domain:   0x10000,
		Bus:      0xe1,
		Dev:      2,
		Func:     3,
		HdrType:  1,
	}
	if got := dev.GetDevInfo(); got != wantInfo {
		t.Errorf("GetDevInfo() = %+v, want %+v", got, wantInfo)
	}
	if got, want := dev.BDFString(), "10000:e1:02.3"; got != want {
		t.Errorf("BDFString() = %q, want %q", got, want)
	}
}

func TestFindDSP(t *testing.T) {
	Init()
	defer Cleanup()
	devs := ScanDevices()
	if !devs.Valid() {
		t.Skip("Skipping test: ScanDevices() found no devices.")
	}
	origDir := sysfsDevicesDir
	t.Cleanup(func() { sysfsDevicesDir = origDir })

	devBDF := devs.BDFString()
	wantInfo := devs.GetDevInfo()

	t.Run("missing sysfs symlink", func(t *testing.T) {
		sysfsDevicesDir = t.TempDir()
		if _, err := devs.FindDSP(); err == nil {
			t.Errorf("FindDSP() with missing symlink succeeded, want error")
		}
	})

	t.Run("parent directory is not a BDF", func(t *testing.T) {
		sysfsDevicesDir = t.TempDir()
		link := filepath.Join(sysfsDevicesDir, devBDF)
		target := filepath.Join("../../../devices/pci0000:00", devBDF)
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("os.Symlink(%q, %q) failed: %v", target, link, err)
		}
		if _, err := devs.FindDSP(); err == nil {
			t.Errorf("FindDSP() with non-BDF parent %q succeeded, want error", target)
		}
	})

	t.Run("populates DSP identity", func(t *testing.T) {
		sysfsDevicesDir = t.TempDir()
		link := filepath.Join(sysfsDevicesDir, devBDF)
		target := filepath.Join("../../../devices/pci0000:00", devBDF, devBDF)
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("os.Symlink(%q, %q) failed: %v", target, link, err)
		}
		dsp, err := devs.FindDSP()
		if err != nil {
			t.Fatalf("FindDSP() unexpected error: %v", err)
		}
		got := dsp.GetDevInfo()
		if got.BDFStr() != devBDF || got.VendorID != wantInfo.VendorID || got.DeviceID != wantInfo.DeviceID {
			t.Errorf("FindDSP().GetDevInfo() = %+v, want BDF %s with IDs %04x:%04x",
				got, devBDF, wantInfo.VendorID, wantInfo.DeviceID)
		}
	})
}

func TestBDFString(t *testing.T) {
	testCases := []struct {
		name string
		dev  Dev
		want string
	}{
		{name: "zero Dev", dev: Dev{}, want: "invalid"},
		{name: "valid Dev", dev: devAt(0, 0x15, 0x01, 0), want: "0000:15:01.0"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.dev.BDFString(); got != tc.want {
				t.Errorf("BDFString() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestExpLnkCap2Speed(t *testing.T) {
	testCases := []struct {
		name    string
		lnkcap2 uint32
		want    uint32
	}{
		{name: "zero", lnkcap2: 0x0, want: 0x0},
		{name: "ignores bit 0 and bits 8+", lnkcap2: 0xffffff01, want: 0x0},
		{name: "gen1 through gen5", lnkcap2: 0x0000003e, want: 0x1f},
		{name: "all 7 speed bits set", lnkcap2: 0x000000fe, want: 0x7f},
		{name: "mixed surrounding bits", lnkcap2: 0xabcd007f, want: 0x3f},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExpLnkCap2Speed(tc.lnkcap2); got != tc.want {
				t.Errorf("ExpLnkCap2Speed(0x%08x) = 0x%x, want 0x%x", tc.lnkcap2, got, tc.want)
			}
		})
	}
}

func TestFindCapability(t *testing.T) {
	newCfg := func(size int, status uint16) []byte {
		cfg := make([]byte, size)
		binary.LittleEndian.PutUint16(cfg[regStatus:], status)
		return cfg
	}
	putCap := func(cfg []byte, off int, id, next uint8) {
		cfg[off], cfg[off+1] = id, next
	}
	putExtCap := func(cfg []byte, off int, id uint16, ver uint8, next uint16) {
		hdr := uint32(id) | uint32(ver&0xf)<<16 | uint32(next&0xfff)<<20
		binary.LittleEndian.PutUint32(cfg[off:], hdr)
	}
	newExtCfg := func(size int) []byte {
		cfg := newCfg(size, statusCapList)
		cfg[RegCapPtr] = 0x40
		putCap(cfg, 0x40, CapIDExp, 0)
		return cfg
	}

	if _, err := FindCapability(Dev{}, CapIDExp, CapTypeNormal); err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Errorf("FindCapability(Dev{}) error = %v, want error containing %q", err, "invalid")
	}

	testCases := []struct {
		name    string
		build   func() []byte
		capID   uint16
		capType uint32
		want    int32
		wantErr bool
	}{
		{name: "unknown capType 0", build: func() []byte { return newExtCfg(cfgSpaceSize) }, capID: CapIDExp, capType: 0, wantErr: true},
		{name: "unknown capType 3", build: func() []byte { return newExtCfg(cfgSpaceSize) }, capID: CapIDExp, capType: 3, wantErr: true},
		{
			name: "status 0xffff",
			build: func() []byte {
				cfg := newCfg(256, 0xffff)
				cfg[RegCapPtr] = 0x40
				putCap(cfg, 0x40, CapIDExp, 0)
				return cfg
			},
			capID: CapIDExp, capType: CapTypeNormal, wantErr: true,
		},
		{
			name: "missing statusCapList",
			build: func() []byte {
				cfg := newCfg(256, 0)
				cfg[RegCapPtr] = 0x40
				putCap(cfg, 0x40, CapIDExp, 0)
				return cfg
			},
			capID: CapIDExp, capType: CapTypeNormal, wantErr: true,
		},
		{
			name: "normal found",
			build: func() []byte {
				cfg := newCfg(256, statusCapList)
				cfg[RegCapPtr] = 0x40
				putCap(cfg, 0x40, 0x01, 0x60)
				putCap(cfg, 0x60, CapIDExp, 0)
				return cfg
			},
			capID: CapIDExp, capType: CapTypeNormal, want: 0x60,
		},
		{
			name: "normal duplicate returns first",
			build: func() []byte {
				cfg := newCfg(256, statusCapList)
				cfg[RegCapPtr] = 0x40
				putCap(cfg, 0x40, 0x05, 0x70)
				putCap(cfg, 0x70, 0x05, 0)
				return cfg
			},
			capID: 0x05, capType: CapTypeNormal, want: 0x40,
		},
		{name: "normal absent", build: func() []byte { return newExtCfg(256) }, capID: 0x05, capType: CapTypeNormal, wantErr: true},
		{name: "normal capID > 0xff", build: func() []byte { return newExtCfg(256) }, capID: 0x0100 | CapIDExp, capType: CapTypeNormal, wantErr: true},
		{
			name: "normal RegCapPtr < 0x40",
			build: func() []byte {
				cfg := newCfg(256, statusCapList)
				cfg[RegCapPtr] = 0x3c
				putCap(cfg, 0x3c, CapIDExp, 0x40)
				putCap(cfg, 0x40, CapIDExp, 0)
				return cfg
			},
			capID: CapIDExp, capType: CapTypeNormal, wantErr: true,
		},
		{
			name: "normal next < 0x40",
			build: func() []byte {
				cfg := newCfg(256, statusCapList)
				cfg[RegCapPtr] = 0x40
				putCap(cfg, 0x40, 0x01, 0x20)
				putCap(cfg, 0x20, CapIDExp, 0)
				return cfg
			},
			capID: CapIDExp, capType: CapTypeNormal, wantErr: true,
		},
		{
			name: "normal RegCapPtr 0xff rejected before masking",
			build: func() []byte {
				cfg := newCfg(256, statusCapList)
				cfg[RegCapPtr] = 0xff
				putCap(cfg, 0xfc, CapIDExp, 0)
				return cfg
			},
			capID: CapIDExp, capType: CapTypeNormal, wantErr: true,
		},
		{
			name: "normal next 0xff rejected before masking",
			build: func() []byte {
				cfg := newCfg(256, statusCapList)
				cfg[RegCapPtr] = 0x40
				putCap(cfg, 0x40, 0x01, 0xff)
				putCap(cfg, 0xfc, CapIDExp, 0)
				return cfg
			},
			capID: CapIDExp, capType: CapTypeNormal, wantErr: true,
		},
		{
			name: "normal unaligned pointers masked to dword",
			build: func() []byte {
				cfg := newCfg(256, statusCapList)
				cfg[RegCapPtr] = 0x43
				putCap(cfg, 0x40, 0x01, 0x63)
				putCap(cfg, 0x60, CapIDExp, 0)
				return cfg
			},
			capID: CapIDExp, capType: CapTypeNormal, want: 0x60,
		},
		{
			name: "normal id 0xff stops walk",
			build: func() []byte {
				cfg := newCfg(256, statusCapList)
				cfg[RegCapPtr] = 0x40
				putCap(cfg, 0x40, 0xff, 0x50)
				putCap(cfg, 0x50, CapIDExp, 0)
				return cfg
			},
			capID: CapIDExp, capType: CapTypeNormal, wantErr: true,
		},
		{
			name: "normal truncated 64B config reads 0xff, not cap 0",
			build: func() []byte {
				cfg := newCfg(64, statusCapList)
				cfg[RegCapPtr] = 0x40
				return cfg
			},
			capID: 0, capType: CapTypeNormal, wantErr: true,
		},
		{
			name: "normal cycle terminates",
			build: func() []byte {
				cfg := newCfg(256, statusCapList)
				cfg[RegCapPtr] = 0x40
				putCap(cfg, 0x40, 0x01, 0x50)
				putCap(cfg, 0x50, 0x02, 0x40)
				return cfg
			},
			capID: CapIDExp, capType: CapTypeNormal, wantErr: true,
		},
		{
			name: "normal 48-slot full traversal matches last and stops on cycle",
			build: func() []byte {
				cfg := newCfg(256, statusCapList)
				cfg[RegCapPtr] = 0x40
				for off := 0x40; off < 0xfc; off += 4 {
					putCap(cfg, off, 0x01, uint8(off+4))
				}
				putCap(cfg, 0xfc, CapIDExp, 0x40)
				return cfg
			},
			capID: CapIDExp, capType: CapTypeNormal, want: 0xfc,
		},
		{
			name: "normal 48-slot full traversal absent cycle",
			build: func() []byte {
				cfg := newCfg(256, statusCapList)
				cfg[RegCapPtr] = 0x40
				for off := 0x40; off < 0xfc; off += 4 {
					putCap(cfg, off, 0x01, uint8(off+4))
				}
				putCap(cfg, 0xfc, 0x01, 0x40)
				return cfg
			},
			capID: CapIDExp, capType: CapTypeNormal, wantErr: true,
		},
		{
			name: "extended gated off without CapIDExp",
			build: func() []byte {
				cfg := newCfg(cfgSpaceSize, statusCapList)
				cfg[RegCapPtr] = 0x40
				putCap(cfg, 0x40, 0x01, 0)
				putExtCap(cfg, 0x100, ExtCapIDSecPCIE, 1, 0)
				return cfg
			},
			capID: ExtCapIDSecPCIE, capType: CapTypeExtended, wantErr: true,
		},
		{name: "extended hdr 0", build: func() []byte { return newExtCfg(cfgSpaceSize) }, capID: 0, capType: CapTypeExtended, wantErr: true},
		{
			name: "extended hdr 0xffffffff stops walk",
			build: func() []byte {
				cfg := newExtCfg(cfgSpaceSize)
				binary.LittleEndian.PutUint32(cfg[0x100:], 0xffffffff)
				putExtCap(cfg, 0xffc, ExtCapIDSecPCIE, 1, 0)
				return cfg
			},
			capID: ExtCapIDSecPCIE, capType: CapTypeExtended, wantErr: true,
		},
		{
			name: "extended null cap id 0 ver 1 matches and chains",
			build: func() []byte {
				cfg := newExtCfg(cfgSpaceSize)
				putExtCap(cfg, 0x100, 0, 1, 0x200)
				putExtCap(cfg, 0x200, ExtCapIDSecPCIE, 1, 0)
				return cfg
			},
			capID: 0, capType: CapTypeExtended, want: 0x100,
		},
		{
			name: "extended last entry next 0",
			build: func() []byte {
				cfg := newExtCfg(cfgSpaceSize)
				putExtCap(cfg, 0x100, 0, 1, 0x200)
				putExtCap(cfg, 0x200, ExtCapIDSecPCIE, 1, 0)
				return cfg
			},
			capID: ExtCapIDSecPCIE, capType: CapTypeExtended, want: 0x200,
		},
		{
			name: "extended entry at 0xffc",
			build: func() []byte {
				cfg := newExtCfg(cfgSpaceSize)
				putExtCap(cfg, 0x100, ExtCapIDSRIOV, 1, 0xffc)
				putExtCap(cfg, 0xffc, ExtCapIDLMR, 1, 0)
				return cfg
			},
			capID: ExtCapIDLMR, capType: CapTypeExtended, want: 0xffc,
		},
		{
			name: "extended corrupt next below 0x100",
			build: func() []byte {
				cfg := newExtCfg(cfgSpaceSize)
				putExtCap(cfg, 0x80, ExtCapIDSecPCIE, 1, 0)
				putExtCap(cfg, 0x100, ExtCapIDSRIOV, 1, 0x80)
				return cfg
			},
			capID: ExtCapIDSecPCIE, capType: CapTypeExtended, wantErr: true,
		},
		{name: "extended truncated 256B config", build: func() []byte { return newExtCfg(256) }, capID: ExtCapIDSecPCIE, capType: CapTypeExtended, wantErr: true},
		{
			name: "extended cycle terminates",
			build: func() []byte {
				cfg := newExtCfg(cfgSpaceSize)
				putExtCap(cfg, 0x100, ExtCapIDSRIOV, 1, 0x200)
				putExtCap(cfg, 0x200, ExtCapIDLMR, 1, 0x100)
				return cfg
			},
			capID: ExtCapIDSecPCIE, capType: CapTypeExtended, wantErr: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			dev, cleanup := devWithConfig(tc.build())
			defer cleanup()
			got, err := FindCapability(dev, tc.capID, tc.capType)
			if (err != nil) != tc.wantErr {
				t.Fatalf("FindCapability(0x%x, %d) error = %v, wantErr %v", tc.capID, tc.capType, err, tc.wantErr)
			}
			if !tc.wantErr && got != tc.want {
				t.Errorf("FindCapability(0x%x, %d) = %#x, want %#x", tc.capID, tc.capType, got, tc.want)
			}
		})
	}
}
