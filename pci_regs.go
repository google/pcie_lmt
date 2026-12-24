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

// PCI-Compatible Configuration Registers header register offsets and field masks.
// See PCI Express Base Specification, Rev. 6.4, Sections 7.5.1.1 (Type 0/1 Common) and 7.5.1.3 (Type 1).
const (
	// RegVendorID is the Vendor ID register offset (16-bit, Section 7.5.1.1.1).
	RegVendorID = 0x00
	// RegDeviceID is the Device ID register offset (16-bit, Section 7.5.1.1.2).
	RegDeviceID = 0x02
	// RegCapPtr is the Capabilities Pointer register offset (8-bit, Section 7.5.1.1.11).
	RegCapPtr = 0x34
	// RegBridgeCtl is the Bridge Control register offset in a Type 1 header (16-bit, Section 7.5.1.3.13).
	RegBridgeCtl = 0x3e
	// BridgeCtlBusReset is the Secondary Bus Reset bit (bit 6) in Bridge Control.
	BridgeCtlBusReset = 0x0040
)

// PCI and PCI Express configuration space layout constants.
// See PCI Express Base Specification, Rev. 6.4, Sections 7.2, 7.5.1, and 7.6.1.
const (
	// ConfigSpaceSize is the PCI-compatible Configuration Space size in bytes (Sections 7.2 and 7.5.1).
	ConfigSpaceSize = 0x100
	// ExtCapStart is the byte offset of the first PCI Express Extended Capability (Section 7.6.1).
	ExtCapStart = 0x100
	// ExtConfigSpaceSize is the total PCI Express Configuration Space size in bytes (Section 7.2, Figure 7-3; Section 7.6, Figure 7-42).
	ExtConfigSpaceSize = 0x1000
)

// FindCapability capability-space selector values.
// These are package-defined selectors passed to FindCapability, not PCIe
// specification constants.
const (
	// CapTypeNormal selects PCI Capability structures in PCI-compatible Configuration Space (offsets 0x40-0xff).
	CapTypeNormal = 1
	// CapTypeExtended selects PCI Express extended capabilities (offsets 0x100-0xfff).
	CapTypeExtended = 2
)

// PCI Capability ID in PCI-compatible Configuration Space.
// See PCI Express Base Specification, Rev. 6.4, Section 7.5.3.1.
const (
	// CapIDExp is the PCI Express Capability ID (Section 7.5.3.1).
	CapIDExp = 0x10
)

// PCI Express Capability Structure register offsets and field masks.
// Offsets are relative to the start of the PCI Express Capability Structure.
// See PCI Express Base Specification, Rev. 6.4, Section 7.5.3.
const (
	// ExpFlags is the PCI Express Capabilities register offset (16-bit, Section 7.5.3.2).
	ExpFlags = 0x02
	// ExpFlagsVersMask selects the Capability Version field (bits 3:0) in ExpFlags.
	ExpFlagsVersMask = 0x000f
	// ExpFlagsTypeMask selects the Device/Port Type field (bits 7:4) in ExpFlags.
	ExpFlagsTypeMask = 0x00f0
	// ExpTypeEndpoint is the PCI Express Endpoint Device/Port Type value (0b0000).
	ExpTypeEndpoint = 0x0
	// ExpTypeUpstream is the Upstream Port of PCI Express Switch value (0b0101).
	ExpTypeUpstream = 0x5

	// ExpDevCtl is the Device Control register offset (16-bit, Section 7.5.3.4).
	ExpDevCtl = 0x08

	// ExpLnkCap is the Link Capabilities register offset (32-bit, Section 7.5.3.6).
	ExpLnkCap = 0x0c
	// ExpLnkCapWidthMask selects the Maximum Link Width field (bits 9:4) in Link Capabilities.
	ExpLnkCapWidthMask = 0x000003f0
	// ExpLnkCapLBNC is the Link Bandwidth Notification Capability bit (bit 21).
	ExpLnkCapLBNC = 0x00200000

	// ExpLnkCtl is the Link Control register offset (16-bit, Section 7.5.3.7).
	ExpLnkCtl = 0x10
	// ExpLnkCtlASPMMask selects the ASPM Control field (bits 1:0) in Link Control.
	ExpLnkCtlASPMMask = 0x0003
	// ExpLnkCtlDisable is the Link Disable bit (bit 4) in Link Control.
	ExpLnkCtlDisable = 0x0010
	// ExpLnkCtlRetrain is the Retrain Link bit (bit 5) in Link Control.
	ExpLnkCtlRetrain = 0x0020
	// ExpLnkCtlHWAutWD is the Hardware Autonomous Width Disable bit (bit 9) in Link Control.
	ExpLnkCtlHWAutWD = 0x0200
	// ExpLnkCtlBWMIE is the Link Bandwidth Management Interrupt Enable bit (bit 10) in Link Control.
	ExpLnkCtlBWMIE = 0x0400

	// ExpLnkSta is the Link Status register offset (16-bit, Section 7.5.3.8).
	ExpLnkSta = 0x12
	// ExpLnkStaSpeedMask selects the Current Link Speed field (bits 3:0) in Link Status.
	ExpLnkStaSpeedMask = 0x000f
	// ExpLnkStaWidthMask selects the Negotiated Link Width field (bits 9:4) in Link Status.
	ExpLnkStaWidthMask = 0x03f0
	// ExpLnkStaTrain is the Link Training bit (bit 11) in Link Status.
	ExpLnkStaTrain = 0x0800
	// ExpLnkStaDLActive is the Data Link Layer Link Active bit (bit 13) in Link Status.
	ExpLnkStaDLActive = 0x2000
	// ExpLnkStaBWMgmt is the Link Bandwidth Management Status bit (bit 14, RW1C) in Link Status.
	ExpLnkStaBWMgmt = 0x4000

	// ExpSltCtl is the Slot Control register offset (16-bit, Section 7.5.3.10).
	ExpSltCtl = 0x18
	// ExpRtCtl is the Root Control register offset (16-bit, Section 7.5.3.12).
	ExpRtCtl = 0x1c

	// ExpDevCap2 is the Device Capabilities 2 register offset (32-bit, Section 7.5.3.15).
	ExpDevCap2 = 0x24
	// ExpDevCap2CTOMask selects the Completion Timeout Ranges Supported field (bits 3:0) in Device Capabilities 2.
	ExpDevCap2CTOMask = 0x0000000f

	// ExpDevCtl2 is the Device Control 2 register offset (16-bit, Section 7.5.3.16).
	ExpDevCtl2 = 0x28
	// ExpDevCtl2CTOMask selects the Completion Timeout Value field (bits 3:0) in Device Control 2.
	ExpDevCtl2CTOMask = 0x000f

	// ExpLnkCap2 is the Link Capabilities 2 register offset (32-bit, Section 7.5.3.18).
	ExpLnkCap2 = 0x2c

	// ExpLnkCtl2 is the Link Control 2 register offset (16-bit, Section 7.5.3.19).
	ExpLnkCtl2 = 0x30
	// ExpLnkCtl2TargetSpeedMask selects the Target Link Speed field (bits 3:0) in Link Control 2.
	ExpLnkCtl2TargetSpeedMask = 0x000f
	// ExpLnkCtl2SpeedDis is the Hardware Autonomous Speed Disable bit (bit 5) in Link Control 2.
	ExpLnkCtl2SpeedDis = 0x0020

	// ExpLnkSta2 is the Link Status 2 register offset (16-bit, Section 7.5.3.20).
	ExpLnkSta2 = 0x32
	// ExpLnkSta2Retimer is the Retimer Presence Detected bit (bit 6) in Link Status 2.
	ExpLnkSta2Retimer = 0x0040
	// ExpLnkSta2TwoRetimers is the Two Retimers Presence Detected bit (bit 7) in Link Status 2.
	ExpLnkSta2TwoRetimers = 0x0080

	// ExpSltCtl2 is the Slot Control 2 register offset (16-bit, Section 7.5.3.22).
	ExpSltCtl2 = 0x38
)

// PCI Express Extended Capability IDs and extended capability register definitions.
// See PCI Express Base Specification, Rev. 6.4, Sections 7.7.3, 7.7.10, 7.9.6, and 9.4.3.
const (
	// ExtCapIDSRIOV is the Single Root I/O Virtualization (SR-IOV) Extended Capability ID (Section 9.4.3.1).
	ExtCapIDSRIOV = 0x0010
	// ExtCapIDSecPCIE is the Secondary PCI Express Extended Capability ID (Section 7.7.3.1).
	ExtCapIDSecPCIE = 0x0019
	// ExtCapIDDVSEC is the Designated Vendor-Specific Extended Capability (DVSEC) ID (Section 7.9.6.1).
	ExtCapIDDVSEC = 0x0023
	// ExtCapIDLMR is the Lane Margining at the Receiver Extended Capability ID (Section 7.7.10.1).
	ExtCapIDLMR = 0x0027
	// LMRPortCap is the Margining Port Capabilities register offset within LMR Extended Capability (16-bit, Section 7.7.10.2).
	LMRPortCap = 0x04
	// LMRPortCapDriverSW is the Margining uses Driver Software bit (bit 0) in Margining Port Capabilities.
	LMRPortCapDriverSW = 0x0001
	// LMRPortSta is the Margining Port Status register offset within LMR Extended Capability (16-bit, Section 7.7.10.3).
	LMRPortSta = 0x06
	// LMRPortStaReady is the Margining Ready bit (bit 0) in Margining Port Status.
	LMRPortStaReady = 0x0001
	// LMRPortStaSWReady is the Margining Software Ready bit (bit 1) in Margining Port Status.
	LMRPortStaSWReady = 0x0002

	// SecLnkCtl3 is the Link Control 3 register offset within Secondary PCI Express Extended Capability (32-bit, Section 7.7.3.2).
	SecLnkCtl3 = 0x04
	// SecLnkCtl3PerformEQ is the Perform Equalization bit (bit 0) in Link Control 3.
	SecLnkCtl3PerformEQ = 0x0001

	// DVSECHeader1 is the Designated Vendor-Specific Header 1 register offset within a DVSEC structure (32-bit, Section 7.9.6.2).
	DVSECHeader1 = 0x04
	// DVSECHeader2 is the Designated Vendor-Specific Header 2 register offset within a DVSEC structure (16-bit, Section 7.9.6.3).
	DVSECHeader2 = 0x08
	// DVSECMinHeaderLen is the minimum DVSEC header size in bytes before Vendor-Specific Registers (Section 7.9.6).
	DVSECMinHeaderLen = 0x0a
)

// ExpLnkCap2Speed extracts the 7-bit Supported Link Speeds Vector (bits 7:1)
// from a PCI Express Link Capabilities 2 register value.
// See PCI Express Base Specification, Rev. 6.4, Section 7.5.3.18.
func ExpLnkCap2Speed(lnkcap2 uint32) uint32 {
	return (lnkcap2 >> 1) & 0x7f
}
