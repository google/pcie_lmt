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
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"flag"
)

func makeFakeDev(t *testing.T, root, bdf, vendor, device string, cfg []byte) Dev {
	t.Helper()
	dir := filepath.Join(root, bdf)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	for name, data := range map[string][]byte{"vendor": []byte(vendor), "device": []byte(device), "config": cfg} {
		if len(data) > 0 {
			if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
				t.Fatalf("WriteFile(%s) failed: %v", name, err)
			}
		}
	}
	domain, bus, dev, fn, err := ParseBDF(bdf)
	if err != nil {
		t.Fatalf("ParseBDF(%q) failed: %v", bdf, err)
	}
	return Dev{d: newPCIDevice(root, bdf, domain, bus, dev, fn)}
}

func devWithConfig(t *testing.T, cfg []byte) Dev {
	t.Helper()
	t.Cleanup(Cleanup)
	return makeFakeDev(t, t.TempDir(), "0000:00:00.0", "0x1ae0\n", "0x0075\n", cfg)
}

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
	wantInfo := PCIDevInfo{
		VendorID: 0x1ae0,
		DeviceID: 0x0075,
		Domain:   0x10000,
		Bus:      0xe1,
		Dev:      2,
		Func:     3,
		HdrType:  1,
	}
	dev := Dev{d: &pciDevice{info: wantInfo, fd: -1}}
	if got := dev.GetDevInfo(); got != wantInfo {
		t.Errorf("GetDevInfo() = %+v, want %+v", got, wantInfo)
	}
	if got, want := dev.BDFString(), "10000:e1:02.3"; got != want {
		t.Errorf("BDFString() = %q, want %q", got, want)
	}
	if got := (Dev{}).GetDevInfo(); got != (PCIDevInfo{}) {
		t.Errorf("Dev{}.GetDevInfo() = %+v, want zero", got)
	}
	if (Dev{}).GetNext().Valid() {
		t.Errorf("Dev{}.GetNext().Valid() = true, want false")
	}
}

func TestFindDSP(t *testing.T) {
	Init()
	defer Cleanup()
	origDir := sysfsDevicesDir
	t.Cleanup(func() { sysfsDevicesDir = origDir })

	devs := devAt(0, 0x15, 0x00, 0)
	devBDF := devs.BDFString()
	const dspBDF = "0000:14:01.0"

	t.Run("invalid Dev", func(t *testing.T) {
		sysfsDevicesDir = t.TempDir()
		if _, err := (Dev{}).FindDSP(); err == nil || !strings.Contains(err.Error(), "invalid PCI device") {
			t.Errorf("Dev{}.FindDSP() error = %v, want error containing %q", err, "invalid PCI device")
		}
	})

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
		cfg := make([]byte, 256)
		cfg[regHeaderType] = 0x81
		makeFakeDev(t, sysfsDevicesDir, dspBDF, "0x8086\n", "0x352a\n", cfg)
		link := filepath.Join(sysfsDevicesDir, devBDF)
		target := filepath.Join("../../../devices/pci0000:00", dspBDF, devBDF)
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("os.Symlink(%q, %q) failed: %v", target, link, err)
		}
		dsp, err := devs.FindDSP()
		if err != nil {
			t.Fatalf("FindDSP() unexpected error: %v", err)
		}
		got := dsp.GetDevInfo()
		if got.BDFStr() != dspBDF || got.VendorID != 0x8086 || got.DeviceID != 0x352a || got.HdrType != 1 {
			t.Errorf("FindDSP().GetDevInfo() = %+v, want %s 8086:352a hdr=1", got, dspBDF)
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
		{name: "unknown capType 0", build: func() []byte { return newExtCfg(ExtConfigSpaceSize) }, capID: CapIDExp, capType: 0, wantErr: true},
		{name: "unknown capType 3", build: func() []byte { return newExtCfg(ExtConfigSpaceSize) }, capID: CapIDExp, capType: 3, wantErr: true},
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
				cfg := newCfg(ExtConfigSpaceSize, statusCapList)
				cfg[RegCapPtr] = 0x40
				putCap(cfg, 0x40, 0x01, 0)
				putExtCap(cfg, 0x100, ExtCapIDSecPCIE, 1, 0)
				return cfg
			},
			capID: ExtCapIDSecPCIE, capType: CapTypeExtended, wantErr: true,
		},
		{name: "extended hdr 0", build: func() []byte { return newExtCfg(ExtConfigSpaceSize) }, capID: 0, capType: CapTypeExtended, wantErr: true},
		{
			name: "extended hdr 0xffffffff stops walk",
			build: func() []byte {
				cfg := newExtCfg(ExtConfigSpaceSize)
				binary.LittleEndian.PutUint32(cfg[0x100:], 0xffffffff)
				putExtCap(cfg, 0xffc, ExtCapIDSecPCIE, 1, 0)
				return cfg
			},
			capID: ExtCapIDSecPCIE, capType: CapTypeExtended, wantErr: true,
		},
		{
			name: "extended null cap id 0 ver 1 matches and chains",
			build: func() []byte {
				cfg := newExtCfg(ExtConfigSpaceSize)
				putExtCap(cfg, 0x100, 0, 1, 0x200)
				putExtCap(cfg, 0x200, ExtCapIDSecPCIE, 1, 0)
				return cfg
			},
			capID: 0, capType: CapTypeExtended, want: 0x100,
		},
		{
			name: "extended last entry next 0",
			build: func() []byte {
				cfg := newExtCfg(ExtConfigSpaceSize)
				putExtCap(cfg, 0x100, 0, 1, 0x200)
				putExtCap(cfg, 0x200, ExtCapIDSecPCIE, 1, 0)
				return cfg
			},
			capID: ExtCapIDSecPCIE, capType: CapTypeExtended, want: 0x200,
		},
		{
			name: "extended entry at 0xffc",
			build: func() []byte {
				cfg := newExtCfg(ExtConfigSpaceSize)
				putExtCap(cfg, 0x100, ExtCapIDSRIOV, 1, 0xffc)
				putExtCap(cfg, 0xffc, ExtCapIDLMR, 1, 0)
				return cfg
			},
			capID: ExtCapIDLMR, capType: CapTypeExtended, want: 0xffc,
		},
		{
			name: "extended corrupt next below 0x100",
			build: func() []byte {
				cfg := newExtCfg(ExtConfigSpaceSize)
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
				cfg := newExtCfg(ExtConfigSpaceSize)
				putExtCap(cfg, 0x100, ExtCapIDSRIOV, 1, 0x200)
				putExtCap(cfg, 0x200, ExtCapIDLMR, 1, 0x100)
				return cfg
			},
			capID: ExtCapIDSecPCIE, capType: CapTypeExtended, wantErr: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			dev := devWithConfig(t, tc.build())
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

func TestScanDevices(t *testing.T) {
	Cleanup()
	defer Cleanup()
	origDir := sysfsDevicesDir
	t.Cleanup(func() { sysfsDevicesDir = origDir })

	missingDir := filepath.Join(t.TempDir(), "missing")
	sysfsDevicesDir = missingDir
	scanLogs := captureLog(t)
	if got := ScanDevices(); got.Valid() {
		t.Fatalf("ScanDevices() on missing dir = %s, want invalid", got.BDFString())
	}
	if got := scanLogs(); !strings.Contains(got, "Failed reading PCI devices directory "+missingDir) {
		t.Errorf("ScanDevices() on missing dir logs = %q, want %q", got, "Failed reading PCI devices directory "+missingDir)
	}
	root := t.TempDir()
	sysfsDevicesDir = root
	if err := os.Mkdir(filepath.Join(root, "not-a-bdf"), 0o755); err != nil {
		t.Fatalf("Mkdir(not-a-bdf): %v", err)
	}
	cfg0, cfg1 := make([]byte, 256), make([]byte, 256)
	cfg0[regHeaderType], cfg1[regHeaderType] = 0x80, 0x01
	makeFakeDev(t, root, "0000:15:01.0", "0x1ae0\n", "0x0075\n", cfg0)
	makeFakeDev(t, root, "10000:e0:01.0", "", "", cfg1)
	makeFakeDev(t, root, "10000:e0:01.1", "0x1ae0\n", "0x0076\n", nil)

	var got []PCIDevInfo
	for d := ScanDevices(); d.Valid(); d = d.GetNext() {
		if d.d.fd != -1 {
			t.Errorf("ScanDevices() left fd %d open on %s", d.d.fd, d.BDFString())
		}
		got = append(got, d.GetDevInfo())
	}
	want := []PCIDevInfo{
		{VendorID: 0x1ae0, DeviceID: 0x0075, Domain: 0, Bus: 0x15, Dev: 1, Func: 0, HdrType: 0},
		{VendorID: 0xffff, DeviceID: 0xffff, Domain: 0x10000, Bus: 0xe0, Dev: 1, Func: 0, HdrType: 1},
		{VendorID: 0x1ae0, DeviceID: 0x0076, Domain: 0x10000, Bus: 0xe0, Dev: 1, Func: 1, HdrType: 0x7f},
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("ScanDevices() = %+v, want %+v", got, want)
	}
	openMu.Lock()
	openCount := len(openDevs)
	openMu.Unlock()
	if openCount != 0 {
		t.Errorf("ScanDevices() tracked %d open fds, want 0", openCount)
	}
}

func TestConfigReadWrite(t *testing.T) {
	defer Cleanup()
	root := t.TempDir()
	dev := makeFakeDev(t, root, "0000:15:00.0", "0x1ae0\n", "0x0075\n", make([]byte, ExtConfigSpaceSize))
	WriteByte(dev, 0x01, 0xab)
	WriteWord(dev, 0x02, 0x1234)
	WriteLong(dev, 0xffc, 0xdeadbeef)
	gotB, gotW, gotL := ReadByte(dev, 0x01), ReadWord(dev, 0x02), ReadLong(dev, 0xffc)
	if gotB != 0xab || gotW != 0x1234 || gotL != 0xdeadbeef {
		t.Errorf("RW mismatch: byte=%#x word=%#x long=%#x", gotB, gotW, gotL)
	}
	WriteByte(Dev{}, 0x01, 0x55)
	WriteWord(dev, 0x01, 0x5555)
	WriteLong(dev, ExtConfigSpaceSize, 0x55555555)
	if ReadByte(dev, 0x01) != 0xab || ReadWord(dev, 0x02) != 0x1234 || ReadLong(dev, 0xffc) != 0xdeadbeef {
		t.Errorf("invalid/unaligned/OOB writes mutated config space")
	}
	shortDev := makeFakeDev(t, root, "0000:15:01.0", "0x1ae0\n", "0x0075\n", make([]byte, 256))
	if ReadByte(Dev{}, 0) != 0xff || ReadByte(dev, -1) != 0xff || ReadWord(dev, 0x01) != 0xffff ||
		ReadLong(dev, 0x02) != 0xffffffff || ReadLong(dev, ExtConfigSpaceSize) != 0xffffffff || ReadLong(shortDev, ExtCapStart) != 0xffffffff {
		t.Errorf("invalid/unaligned/negative/OOB/short reads did not return all-ones")
	}
	partialDev := makeFakeDev(t, root, "0000:15:03.0", "0x1ae0\n", "0x0075\n", make([]byte, 258))
	missingDev := makeFakeDev(t, root, "0000:15:04.0", "0x1ae0\n", "0x0075\n", nil)
	for _, tc := range []struct {
		name string
		d    *pciDevice
		addr int32
		size int
		want bool
	}{
		{"nil dev", nil, 0, 1, false},
		{"unaligned word", dev.d, 0x01, 2, false},
		{"unaligned long", dev.d, 0x02, 4, false},
		{"negative addr", dev.d, -1, 1, false},
		{"OOB ExtConfigSpaceSize", dev.d, ExtConfigSpaceSize, 4, false},
		{"max 0xfff 1B", dev.d, 0xfff, 1, true},
		{"max 0xffe 2B", dev.d, 0xffe, 2, true},
		{"EOF at 0x100 on 256B", shortDev.d, ExtCapStart, 4, false},
		{"partial 4B at 0x100 on 258B", partialDev.d, ExtCapStart, 4, false},
		{"missing config ENOENT", missingDev.d, 0, 1, false},
	} {
		if got := readConfig(tc.d, tc.addr, make([]byte, tc.size)); got != tc.want {
			t.Errorf("%s: readConfig = %v, want %v", tc.name, got, tc.want)
		}
	}
	roCfg := make([]byte, 256)
	binary.LittleEndian.PutUint16(roCfg[0x00:], 0x8086)
	roDev := makeFakeDev(t, root, "0000:15:02.0", "0x8086\n", "0x352a\n", roCfg)
	if err := os.Chmod(roDev.d.configPath, 0o444); err != nil {
		t.Fatalf("Chmod(0444): %v", err)
	}
	if ReadWord(roDev, 0x00) != 0x8086 {
		t.Fatalf("initial ReadWord != 0x8086")
	}
	t.Run("failed write upgrade preserves RDONLY fd", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses 0444 file mode")
		}
		fdBefore := roDev.d.fd
		WriteWord(roDev, 0x00, 0x1234)
		if roDev.d.fd != fdBefore || roDev.d.rw || ReadWord(roDev, 0x00) != 0x8086 {
			t.Errorf("failed write upgrade corrupted RDONLY fd: fd=%d (was %d) rw=%v", roDev.d.fd, fdBefore, roDev.d.rw)
		}
	})
}

func TestIOConfigWidthsPromotionAndCloseFD(t *testing.T) {
	Cleanup()
	defer Cleanup()
	root := t.TempDir()
	dev := makeFakeDev(t, root, "0000:15:05.0", "0x1ae0\n", "0x0075\n", make([]byte, ExtConfigSpaceSize)).d
	for _, tc := range []struct {
		name string
		addr int32
		size int
	}{
		{"len=0 at 0", 0, 0},
		{"len=3 at 1", 1, 3},
		{"len=8 at 0", 0, 8},
		{"negative addr", -1, 1},
		{"OOB ExtConfigSpaceSize", ExtConfigSpaceSize, 4},
	} {
		for _, write := range []bool{false, true} {
			if ioConfig(dev, tc.addr, make([]byte, tc.size), write) || dev.fd != -1 {
				t.Errorf("%s (write=%v): unexpectedly succeeded or opened fd=%d", tc.name, write, dev.fd)
			}
		}
	}
	logged := captureLog(t)
	if ioConfig(dev, -1, []byte{0}, false) || ioConfig(nil, 0, []byte{0}, false) {
		t.Fatal("invalid ioConfig unexpectedly succeeded")
	}
	if got := logged(); !strings.Contains(got, "BDF[0000:15:05.0]: Invalid config access") || !strings.Contains(got, "BDF[invalid]: Invalid config access") {
		t.Errorf("invalid ioConfig logs = %q, want device BDF and invalid BDF", got)
	}
	var buf [2]byte
	if !readConfig(dev, 0, buf[:]) || dev.rw || dev.fd < 0 {
		t.Fatalf("initial readConfig failed: fd=%d rw=%v", dev.fd, dev.rw)
	}
	oldFD, openBefore := dev.fd, len(openDevs)
	if !readConfig(dev, 0, buf[:]) || dev.fd != oldFD || dev.rw {
		t.Errorf("repeated readConfig altered fd: fd=%d (was %d) rw=%v", dev.fd, oldFD, dev.rw)
	}
	if !ioConfig(dev, 0, []byte{0x34, 0x12}, true) {
		t.Fatal("O_RDONLY -> O_RDWR promotion failed")
	}
	var tmp [1]byte
	if _, err := syscall.Pread(oldFD, tmp[:], 0); !dev.rw || dev.fd == oldFD || !errors.Is(err, syscall.EBADF) || len(openDevs) != openBefore {
		t.Errorf("promotion state: fd=%d (old=%d) rw=%v preadErr=%v openDevs=%d (was %d)", dev.fd, oldFD, dev.rw, err, len(openDevs), openBefore)
	}
	curFD := dev.fd
	if !readConfig(dev, 0, buf[:]) || dev.fd != curFD || !dev.rw {
		t.Errorf("post-promotion readConfig altered fd: fd=%d (was %d) rw=%v", dev.fd, curFD, dev.rw)
	}
	if !ioConfig(dev, 2, []byte{0x78, 0x56}, true) || dev.fd != curFD || !dev.rw {
		t.Errorf("repeated write altered fd: fd=%d (was %d) rw=%v", dev.fd, curFD, dev.rw)
	}
	dev.mu.Lock()
	dev.closeFDLocked()
	dev.mu.Unlock()
	if _, err := syscall.Pread(curFD, tmp[:], 0); dev.fd != -1 || dev.rw || !dev.tracked || !errors.Is(err, syscall.EBADF) {
		t.Errorf("closeFDLocked() left fd=%d rw=%v tracked=%v preadErr=%v", dev.fd, dev.rw, dev.tracked, err)
	}
	dev.mu.Lock()
	dev.closeFDLocked()
	dev.mu.Unlock()
	if dev.fd != -1 || dev.rw || !dev.tracked {
		t.Errorf("closeFDLocked() on closed dev altered state: fd=%d rw=%v tracked=%v", dev.fd, dev.rw, dev.tracked)
	}
	rawFD, err := syscall.Open(dev.configPath, syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	untracked := &pciDevice{fd: rawFD, rw: true}
	untracked.mu.Lock()
	untracked.closeFDLocked()
	untracked.mu.Unlock()
	if _, err := syscall.Pread(rawFD, tmp[:], 0); untracked.fd != -1 || untracked.rw || untracked.tracked || !errors.Is(err, syscall.EBADF) {
		t.Errorf("untracked closeFDLocked() left fd=%d rw=%v tracked=%v preadErr=%v", untracked.fd, untracked.rw, untracked.tracked, err)
	}
	shortPath := filepath.Join(root, "short")
	if err := os.WriteFile(shortPath, make([]byte, 2), 0o644); err != nil {
		t.Fatalf("WriteFile(short): %v", err)
	}
	shortLogs := captureLog(t)
	if readConfig(&pciDevice{configPath: shortPath, fd: -1}, 0, make([]byte, 4)) || shortLogs() != "" {
		t.Errorf("short readConfig should fail quietly, got logs = %q", shortLogs())
	}
}

// captureLog enables logtostderr and redirects os.Stderr to a temporary file
// until t finishes. Callers must not run in parallel.
func captureLog(t *testing.T) func() string {
	t.Helper()
	fl := flag.Lookup("logtostderr")
	if fl == nil {
		t.Fatal("flag logtostderr not registered")
	}
	f, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatalf("os.CreateTemp() failed: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	origStderr := os.Stderr
	os.Stderr = f
	t.Cleanup(func() { os.Stderr = origStderr })
	orig := fl.Value.String()
	if err := flag.Set("logtostderr", "true"); err != nil {
		t.Fatalf("flag.Set(logtostderr) failed: %v", err)
	}
	t.Cleanup(func() { _ = flag.Set("logtostderr", orig) })
	return func() string {
		data, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatalf("os.ReadFile(%q) failed: %v", f.Name(), err)
		}
		return string(data)
	}
}

func TestSysfsHelpers(t *testing.T) {
	root := t.TempDir()
	cfg := make([]byte, 256)
	cfg[regHeaderType] = 0x81
	d1 := makeFakeDev(t, root, "0000:15:00.0", "0x1ae0\n", "0X1aB2\n", cfg).d
	if d1.info.DeviceID != 0x1ab2 || d1.info.HdrType != 0x01 {
		t.Errorf("d1 info = %+v, want DeviceID=0x1ab2 HdrType=0x01", d1.info)
	}
	dMissing := makeFakeDev(t, root, "0000:15:01.0", "", "", nil).d
	dShort := makeFakeDev(t, root, "0000:15:02.0", "", "", make([]byte, 4)).d
	if dMissing.info.HdrType != 0x7f || dShort.info.HdrType != 0x7f {
		t.Errorf("HdrType missing=%#x short=%#x, want 0x7f", dMissing.info.HdrType, dShort.info.HdrType)
	}
	missing := filepath.Join(root, "missing")
	hexLogs := captureLog(t)
	if got := readHexUint16(missing); got != 0xffff {
		t.Errorf("readHexUint16(missing) = %#x, want 0xffff", got)
	}
	if got := hexLogs(); !strings.Contains(got, "Failed reading "+missing) {
		t.Errorf("readHexUint16(missing) logs = %q, want %q", got, "Failed reading "+missing)
	}
	byteLogs := captureLog(t)
	if got := readByteOnce(missing, regHeaderType); got != 0xff {
		t.Errorf("readByteOnce(missing) = %#x, want 0xff", got)
	}
	if got := byteLogs(); !strings.Contains(got, "Failed opening "+missing) {
		t.Errorf("readByteOnce(missing) logs = %q, want %q", got, "Failed opening "+missing)
	}
	for _, tc := range []struct {
		name, content string
		want          uint16
	}{
		{"empty", "", 0xffff},
		{"malformed", "0xzzzz\n", 0xffff},
		{"overflow", "0x10000\n", 0xffff},
		{"bare 0X", "0X\n", 0xffff},
		{"double prefix", "0x0X1234\n", 0xffff},
		{"upper 0X", "0X1aB2\n", 0x1ab2},
	} {
		p := filepath.Join(root, tc.name)
		if err := os.WriteFile(p, []byte(tc.content), 0o644); err != nil {
			t.Fatalf("WriteFile(%s): %v", tc.name, err)
		}
		if got := readHexUint16(p); got != tc.want {
			t.Errorf("readHexUint16(%s=%q) = %#x, want %#x", tc.name, tc.content, got, tc.want)
		}
	}
	tries := 0
	if v, err := retryEINTR(func() (int, error) {
		tries++
		if tries < 3 {
			return -1, syscall.EINTR
		}
		return 7, nil
	}); err != nil || v != 7 || tries != 3 {
		t.Errorf("retryEINTR(EINTR->OK) = (%d, %v, tries=%d), want (7, nil, 3)", v, err, tries)
	}
	tries = 0
	if _, err := retryEINTR(func() (int, error) {
		tries++
		return -1, syscall.EIO
	}); !errors.Is(err, syscall.EIO) || tries != 1 {
		t.Errorf("retryEINTR(EIO) = (%v, tries=%d), want (EIO, 1)", err, tries)
	}
}

func TestConcurrentIOAndCleanup(t *testing.T) {
	defer Cleanup()
	dev := makeFakeDev(t, t.TempDir(), "0000:15:00.0", "0x1ae0\n", "0x0075\n", make([]byte, ExtConfigSpaceSize))
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			var rbuf, wbuf [2]byte
			for j := range 25 {
				if !readConfig(dev.d, 0x00, rbuf[:]) {
					t.Errorf("readConfig failed at iter %d", j)
				}
				binary.LittleEndian.PutUint16(wbuf[:], uint16(j))
				if !ioConfig(dev.d, 0x04, wbuf[:], true) {
					t.Errorf("ioConfig write failed at iter %d", j)
				}
			}
		})
	}
	wg.Go(func() {
		for range 10 {
			Cleanup()
		}
	})
	wg.Wait()
	Cleanup()
	openMu.Lock()
	openCount := len(openDevs)
	openMu.Unlock()
	if dev.d.fd != -1 || dev.d.rw || dev.d.tracked || openCount != 0 {
		t.Errorf("post-Cleanup state: fd=%d rw=%v tracked=%v openDevs=%d", dev.d.fd, dev.d.rw, dev.d.tracked, openCount)
	}
	if info := dev.GetDevInfo(); info.VendorID != 0x1ae0 || dev.BDFString() != "0000:15:00.0" {
		t.Errorf("post-Cleanup GetDevInfo() = %+v, BDF = %s", info, dev.BDFString())
	}
	var rb [2]byte
	if !readConfig(dev.d, 0x00, rb[:]) || dev.d.fd < 0 || !dev.d.tracked {
		t.Errorf("post-cleanup reopen failed: fd=%d tracked=%v", dev.d.fd, dev.d.tracked)
	}
}
