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

// Package pciutils provides Linux sysfs PCI configuration space access and
// device discovery for PCIe diagnostics.
package pciutils

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"

	log "github.com/golang/glog"
)

// PCIe Base Specification Rev. 6.4 configuration space constants.
const (
	regStatus        = 0x06  // Status register (Sec. 7.5.1.1.4).
	statusCapList    = 0x10  // Status Capabilities List bit (Sec. 7.5.1.1.4).
	regHeaderType    = 0x0e  // Header Type register (Sec. 7.5.1.1.9).
	headerLayoutMask = 0x7f  // Header Layout bits 6:0 (Sec. 7.5.1.1.9).
	extCapStart      = 0x100 // First PCIe Extended Capability offset (Sec. 7.6).
	cfgSpaceSize     = 4096  // PCIe extended config space size (Sec. 7.6).
)

// Dev is an opaque handle to a discovered PCI device.
type Dev struct {
	d *pciDevice
}

type pciDevice struct {
	info        PCIDevInfo
	configPath  string
	next        *pciDevice
	mu          sync.Mutex // Lock order: d.mu -> openMu.
	fd          int        // Initialized to -1 by newPCIDevice; zero value aliases stdin.
	rw, tracked bool
}

// PCIDevInfo holds a PCI device's identity, BDF address, and header layout type.
type PCIDevInfo struct {
	VendorID, DeviceID uint16
	// Domain is the full PCI domain, which can exceed 16 bits, e.g. Intel VMD
	// domains start at 0x10000.
	Domain         int32
	Bus, Dev, Func uint8
	HdrType        int32
}

// GetDevInfo returns a snapshot of the device's immutable identity and BDF metadata.
// It acquires no locks and remains safe to call after Cleanup.
func (dev Dev) GetDevInfo() PCIDevInfo {
	if dev.d == nil {
		return PCIDevInfo{}
	}
	return dev.d.info
}

// BDFStr gets the device's BDF as a string, e.g. "0000:16:00.0".
func (d PCIDevInfo) BDFStr() string {
	return fmt.Sprintf("%04x:%02x:%02x.%d", d.Domain, d.Bus, d.Dev, d.Func)
}

// Lock order: d.mu -> openMu.
var openMu sync.Mutex
var openDevs []*pciDevice

var sysfsDevicesDir = "/sys/bus/pci/devices"

// WriteByte writes an 8-bit value to the device's PCI configuration space.
func WriteByte(dev Dev, addr int32, val uint8) {
	writeConfig(dev.d, addr, []byte{val})
}

// WriteWord writes a little-endian 16-bit value to the device's PCI configuration space.
func WriteWord(dev Dev, addr int32, val uint16) {
	var buf [2]byte
	binary.LittleEndian.PutUint16(buf[:], val)
	writeConfig(dev.d, addr, buf[:])
}

// WriteLong writes a little-endian 32-bit value to the device's PCI configuration space.
func WriteLong(dev Dev, addr int32, val uint32) {
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], val)
	writeConfig(dev.d, addr, buf[:])
}

// ReadByte reads an 8-bit value from PCI configuration space, returning 0xff on error.
func ReadByte(dev Dev, addr int32) uint8 {
	var buf [1]byte
	if !readConfig(dev.d, addr, buf[:]) {
		return 0xff
	}
	return buf[0]
}

// ReadWord reads a 16-bit little-endian value from PCI configuration space, returning 0xffff on error.
func ReadWord(dev Dev, addr int32) uint16 {
	var buf [2]byte
	if !readConfig(dev.d, addr, buf[:]) {
		return 0xffff
	}
	return binary.LittleEndian.Uint16(buf[:])
}

// ReadLong reads a 32-bit little-endian value from PCI configuration space, returning 0xffffffff on error.
func ReadLong(dev Dev, addr int32) uint32 {
	var buf [4]byte
	if !readConfig(dev.d, addr, buf[:]) {
		return 0xffffffff
	}
	return binary.LittleEndian.Uint32(buf[:])
}

// GetNext returns the next device in the scanned list, or an invalid Dev at the end.
func (dev Dev) GetNext() Dev {
	if dev.d == nil {
		return Dev{}
	}
	return Dev{d: dev.d.next}
}

// Init is an idempotent no-op retained for compatibility with callers.
func Init() {}

// Cleanup closes all cached configuration-space file descriptors.
func Cleanup() {
	openMu.Lock()
	devs := openDevs
	openDevs = nil
	openMu.Unlock()
	for _, d := range devs {
		d.mu.Lock()
		d.closeFDLocked()
		d.tracked = false
		d.mu.Unlock()
	}
}

// ScanDevices enumerates PCI devices from sysfs and returns the head of the device list.
func ScanDevices() Dev {
	entries, err := os.ReadDir(sysfsDevicesDir)
	if err != nil {
		log.Errorf("Failed reading PCI devices directory %s: %v", sysfsDevicesDir, err)
		return Dev{}
	}
	var head *pciDevice
	tail := &head
	for _, entry := range entries {
		domain, bus, dev, fn, err := ParseBDF(entry.Name())
		if err != nil {
			continue
		}
		d := newPCIDevice(sysfsDevicesDir, entry.Name(), domain, bus, dev, fn)
		*tail = d
		tail = &d.next
	}
	return Dev{d: head}
}

func retryEINTR(fn func() (int, error)) (int, error) {
	for {
		if v, err := fn(); !errors.Is(err, syscall.EINTR) {
			return v, err
		}
	}
}

func preadOnce(fd int, buf []byte, offset int64) (int, error) {
	return retryEINTR(func() (int, error) { return syscall.Pread(fd, buf, offset) })
}

func pwriteOnce(fd int, buf []byte, offset int64) (int, error) {
	return retryEINTR(func() (int, error) { return syscall.Pwrite(fd, buf, offset) })
}

// closeFDLocked closes d's cached config fd if open, leaving d.tracked untouched.
// Caller must hold d.mu.
func (d *pciDevice) closeFDLocked() {
	if d.fd >= 0 {
		_ = syscall.Close(d.fd)
		d.fd = -1
	}
	d.rw = false
}

func ioConfig(d *pciDevice, addr int32, buf []byte, write bool) bool {
	// Validate device, 1/2/4-byte width (before int32 narrowing), config-space bounds, and natural alignment.
	size := len(buf)
	if d == nil || (size != 1 && size != 2 && size != 4) || addr < 0 || addr > cfgSpaceSize-int32(size) || addr&(int32(size)-1) != 0 {
		bdf := "invalid"
		if d != nil {
			bdf = d.info.BDFStr()
		}
		log.Errorf("BDF[%s]: Invalid config access of %d bytes at %#x", bdf, size, addr)
		return false
	}
	// Select the read or write helper and serialize fd lifecycle with I/O under d.mu.
	op, doIO := "read", preadOnce
	if write {
		op, doIO = "write", pwriteOnce
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	// Lazily open config (or upgrade O_RDONLY to O_RDWR for writes) and track d once in openDevs.
	if d.fd < 0 || (write && !d.rw) {
		flags := syscall.O_RDONLY | syscall.O_CLOEXEC
		if write {
			flags = syscall.O_RDWR | syscall.O_CLOEXEC
		}
		fd, err := retryEINTR(func() (int, error) { return syscall.Open(d.configPath, flags, 0) })
		if err != nil {
			log.Errorf("BDF[%s]: Failed opening %s for %s: %v", d.info.BDFStr(), d.configPath, op, err)
			return false
		}
		// Open succeeded; close the prior fd if one was cached, then install the new fd and mode.
		if d.fd >= 0 {
			_ = syscall.Close(d.fd)
		}
		d.fd, d.rw = fd, write
		if !d.tracked {
			openMu.Lock()
			openDevs = append(openDevs, d)
			openMu.Unlock()
			d.tracked = true
		}
	}
	// Execute the positioned transfer; close the cached fd on ENODEV and leave d.tracked intact.
	n, err := doIO(d.fd, buf, int64(addr))
	if err != nil {
		if errors.Is(err, syscall.ENODEV) {
			d.closeFDLocked()
		}
		log.Errorf("BDF[%s]: Config %s of %d bytes at %#x failed (n=%d): %v", d.info.BDFStr(), op, size, addr, n, err)
		return false
	}
	// Reject short transfers; only log short writes, leaving short reads silent to match libpci sysfs.c.
	if n != size {
		if write {
			log.Errorf("BDF[%s]: Short config write of %d bytes at %#x (n=%d)", d.info.BDFStr(), size, addr, n)
		}
		return false
	}
	return true
}

func readConfig(d *pciDevice, addr int32, buf []byte) bool { return ioConfig(d, addr, buf, false) }
func writeConfig(d *pciDevice, addr int32, buf []byte)     { ioConfig(d, addr, buf, true) }

func readHexUint16(filePath string) uint16 {
	data, err := os.ReadFile(filePath)
	if err != nil {
		log.Warningf("Failed reading %s: %v", filePath, err)
		return 0xffff
	}
	s := strings.TrimSpace(string(data))
	if after, ok := strings.CutPrefix(s, "0x"); ok {
		s = after
	} else {
		s = strings.TrimPrefix(s, "0X")
	}
	v, err := strconv.ParseUint(s, 16, 16)
	if err != nil {
		log.Warningf("Failed parsing hex uint16 from %s: %v", filePath, err)
		return 0xffff
	}
	return uint16(v)
}

func readByteOnce(cfgPath string, offset int64) uint8 {
	fd, err := retryEINTR(func() (int, error) { return syscall.Open(cfgPath, syscall.O_RDONLY|syscall.O_CLOEXEC, 0) })
	if err != nil {
		log.Warningf("Failed opening %s: %v", cfgPath, err)
		return 0xff
	}
	defer syscall.Close(fd)
	var buf [1]byte
	n, err := preadOnce(fd, buf[:], offset)
	if err != nil {
		log.Warningf("Failed reading %s at %#x: %v", cfgPath, offset, err)
		return 0xff
	}
	if n != 1 {
		log.Warningf("Short read of %s at %#x (n=%d)", cfgPath, offset, n)
		return 0xff
	}
	return buf[0]
}

func newPCIDevice(baseDir, bdf string, domain, bus, dev, fn int) *pciDevice {
	devDir := path.Join(baseDir, bdf)
	cfgPath := path.Join(devDir, "config")
	return &pciDevice{
		info: PCIDevInfo{
			VendorID: readHexUint16(path.Join(devDir, "vendor")),
			DeviceID: readHexUint16(path.Join(devDir, "device")),
			Domain:   int32(domain),
			Bus:      uint8(bus),
			Dev:      uint8(dev),
			Func:     uint8(fn),
			HdrType:  int32(readByteOnce(cfgPath, regHeaderType) & headerLayoutMask),
		},
		configPath: cfgPath,
		fd:         -1,
	}
}

// bdfRE matches a PCI device name in the sysfs format, e.g. "0000:15:01.0".
// The domain can be wider than 4 hex digits, e.g. Intel VMD domains start at
// 0x10000.
var bdfRE = regexp.MustCompile(`^([0-9a-fA-F]{1,8}):([0-9a-fA-F]{1,2}):([0-9a-fA-F]{1,2})\.([0-7])$`)

// ParseBDF parses a PCI device name in the sysfs format, e.g. "0000:15:01.0".
// It rejects trailing input and out-of-range fields: the domain must fit in an
// int32, and the device number must be at most 0x1f.
func ParseBDF(name string) (domain, bus, dev, fn int, err error) {
	m := bdfRE.FindStringSubmatch(name)
	if len(m) == 0 {
		return 0, 0, 0, 0, fmt.Errorf("%q is not a BDF in the DDDD:BB:dd.f format", name)
	}
	// The regexp bounds the bus to 0xff and the function to 7.
	d, err := strconv.ParseUint(m[1], 16, 31)
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("domain of %q out of range: %w", name, err)
	}
	v, err := strconv.ParseUint(m[3], 16, 5)
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("device of %q out of range: %w", name, err)
	}
	b, _ := strconv.ParseUint(m[2], 16, 8)
	f, _ := strconv.ParseUint(m[4], 10, 3)
	return int(d), int(b), int(v), int(f), nil
}

// FindDSP identifies the downstream port (DSP) of an upstream port (USP).
func (dev Dev) FindDSP() (Dev, error) {
	if !dev.Valid() {
		return Dev{}, errors.New("cannot find a DSP for an invalid PCI device")
	}
	devName := dev.BDFString()
	devPath := path.Join(sysfsDevicesDir, devName)
	dspPath, err := os.Readlink(devPath)
	if err != nil {
		log.Errorf("BDF[%s]: Failed accessing the device path: %s. Error: %s", devName, devPath, err.Error())
		return Dev{}, err
	}
	dspName := path.Base(path.Dir(dspPath))
	domain, b, d, f, err := ParseBDF(dspName)
	if err != nil {
		log.Errorf("BDF[%s]: Failed parsing DSP BDF: %s. Error: %v", devName, dspName, err)
		return Dev{}, err
	}
	return Dev{d: newPCIDevice(sysfsDevicesDir, dspName, domain, b, d, f)}, nil
}

// BDFString gets a device's BDF as a string, or "invalid" if dev is not a valid device.
func (dev Dev) BDFString() string {
	if dev.d == nil {
		return "invalid"
	}
	return dev.d.info.BDFStr()
}

// devAt returns a Dev with only its BDF filled in, for tests. It has no access to the config space.
func devAt(domain int, bus, dev, fn uint8) Dev {
	return Dev{d: &pciDevice{info: PCIDevInfo{Domain: int32(domain), Bus: bus, Dev: dev, Func: fn}, fd: -1}}
}

// Valid returns whether Dev represents a valid device.
func (dev Dev) Valid() bool {
	return dev.d != nil
}

// findNormalCap walks conventional PCI capabilities (0x40..0xff).
func findNormalCap(dev Dev, capID uint16) (int32, bool) {
	// Bail out if Status reads 0xffff (unresponsive/unreadable) or lacks the Capabilities List bit.
	if st := ReadWord(dev, regStatus); st == 0xffff || st&statusCapList == 0 {
		return 0, false
	}
	// Read the head pointer from RegCapPtr and reject raw 0xff before masking reserved bits (0xff &^ 3 == 0xfc).
	rawPtr := ReadByte(dev, RegCapPtr)
	if rawPtr == 0xff {
		return 0, false
	}
	// Walk dword-aligned slots in 0x40..0xfc; next == 0 exits via addr >= 0x40, and seen stops cycles.
	var seen [extCapStart / 4]bool
	for addr := int32(rawPtr) &^ 3; addr >= 0x40 && addr < extCapStart && !seen[addr/4]; {
		seen[addr/4] = true
		// Read the capability ID (low byte) and next pointer (high byte); stop if ID is 0xff.
		hdr := ReadWord(dev, addr)
		id := uint8(hdr)
		if id == 0xff {
			break
		}
		if uint16(id) == capID {
			return addr, true
		}
		// Advance to the next dword-aligned offset, rejecting raw 0xff before masking reserved bits.
		next := uint8(hdr >> 8)
		if next == 0xff {
			break
		}
		addr = int32(next) &^ 3
	}
	return 0, false
}

// findExtendedCap walks PCIe extended capabilities (0x100..0xffc).
func findExtendedCap(dev Dev, capID uint16) (int32, bool) {
	// Bail out if the device lacks a PCI Express capability; extended config space requires PCIe.
	if _, ok := findNormalCap(dev, CapIDExp); !ok {
		return 0, false
	}
	// Walk dword-aligned slots in 0x100..0xffc; next == 0 exits via addr >= extCapStart, and seen stops cycles.
	var seen [cfgSpaceSize / 4]bool
	for addr := int32(extCapStart); addr >= extCapStart && addr <= cfgSpaceSize-4 && !seen[addr/4]; {
		seen[addr/4] = true
		// Read the 32-bit header (ID in bits 15:0, next offset in bits 31:20); stop on 0 or 0xffffffff.
		hdr := ReadLong(dev, addr)
		if hdr == 0 || hdr == 0xffffffff {
			break
		}
		if uint16(hdr&0xffff) == capID {
			return addr, true
		}
		// Advance to the next dword-aligned offset (bits 31:20), clearing reserved low bits.
		addr = int32((hdr >> 20) & 0xffc)
	}
	return 0, false
}

// FindCapability searches the PCI device's capability list by reading live config space without caching.
// capType specifies whether it is a conventional PCI capability (CapTypeNormal) or a PCIe extended capability (CapTypeExtended).
// It returns the offset of the capability structure.
func FindCapability(dev Dev, capID uint16, capType uint32) (int32, error) {
	if !dev.Valid() {
		return 0, fmt.Errorf("PCI capability 0x%x (type %d) not found on device %s", capID, capType, dev.BDFString())
	}
	switch capType {
	case CapTypeNormal:
		if addr, ok := findNormalCap(dev, capID); ok {
			return addr, nil
		}
	case CapTypeExtended:
		if addr, ok := findExtendedCap(dev, capID); ok {
			return addr, nil
		}
	}
	return 0, fmt.Errorf("PCI capability 0x%x (type %d) not found on device %s", capID, capType, dev.BDFString())
}
