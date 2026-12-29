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

// Package linktrain is a PCIe link Training Test.
// This test repeatedly retrains or resets the PCIe links selected by link_target,
// and checks/logs specified PCI config registers.
// The links and config registers are specified in a LinkTrain message (ltt.proto).
// The results are also logged as a LinkTrain message per link.
// LinkTrain.method selects Link Retrain (default), Link Retrain with equalization, Secondary
// Bus Reset (Hot Reset), link disable/re-enable, or Target Link Speed stepping.
// PCI configuration space is accessed through package pciutils.
package linktrain

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	log "github.com/golang/glog"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	pci "pciutils"

	structpb "google.golang.org/protobuf/types/known/structpb"
	timestamppb "google.golang.org/protobuf/types/known/timestamppb"
	ocppb "ocpdiag/results_go_proto"
	pb "ltt_go.proto"
)

const (
	numLinks = 8 // Estimated number of links to be tested. 8 is usually enough.

	// Wait time related constants.

	defaultReenableWaitAfterDisable time.Duration = 150 * time.Millisecond
	defaultSbrWaitTrainTime         time.Duration = 2000 * time.Millisecond

	// defaultSpeedStepTimeout is the default time for an M_SPEED_STEP step to reach its speed.
	defaultSpeedStepTimeout time.Duration = 100 * time.Millisecond
	// defaultSpeedStepEQTimeout is the default per-step timeout for M_SPEED_STEP when perform_eq
	// is enabled, leaving headroom for PCIe Link Equalization.
	defaultSpeedStepEQTimeout time.Duration = 500 * time.Millisecond

	// Target Link Speed related constants for M_SPEED_STEP.

	// minEQSpeed is the lowest Target Link Speed (8.0 GT/s) that supports Link Equalization.
	minEQSpeed = uint16(3)

	// Completion Timeout (DevCap2/DevCtl2) constants per PCIe 6.4 Sec. 7.5.3.15-16.
	pcieCapMinVerDevCtl2 = uint16(2)
	// Valid DevCap2[3:0] encodings per PCIe 6.4 Table 7-33 (bits 0x0..0x3, 0x6..0x7, 0xe..0xf; all others are Reserved).
	validDevCap2CTOMask = uint16(0b1100_0000_1100_1111)

	// PCIe extended capability traversal constants.

	// PcieExtCapStart is the starting offset of the PCIe Extended Capabilities in Config Space.
	//
	// See PCIe Spec 6.4 Ch. 7.6.1 Extended Capabilities in Configuration Space.
	PcieExtCapStart = pci.ExtCapStart

	// CXL Flex Bus Port DVSEC constants per PCIe Base Spec 6.4 Sec. 7.9.6 and CXL Spec Sec. 8.2.1.3.
	cxlDVSECVendorID       = uint16(0x1e98)
	cxlFlexBusPortDVSECID  = uint16(0x0007)
	cxlFlexBusMinLen       = uint16(0x10)
	cxlFlexBusStatusOffset = int32(0x0e)
	cxlFlexBusActiveMask   = uint16(0x0007) // Cache_Enabled (bit 0) | IO_Enabled (bit 1) | Mem_Enabled (bit 2).
	cxlMinSpeedStep        = int32(3)       // Gen 3 (8.0 GT/s).

	deviceUnresponsiveVerdict = "ltt-device-unresponsive"
)

var (
	// ocpPipe points to the ocp artifact streaming pipe shared by all link goroutines.
	ocpPipe     *os.File
	ocpPipeLock sync.Mutex
	// seqNum is a shared monotonically increasing counter for determining if any artifact is lost.
	seqNum atomic.Int32
	// testRunStart is the OCP starting message
	testRunStart *ocppb.TestRunStart
	// testRunEnd tracks the OCP TestStatus and TestResult
	testRunEnd *ocppb.TestRunEnd

	// linktrain pbtxt filename
	cfgfn string
	// Lts is link training test results
	Lts []*Linktest
	// Teardownwait is how long M_SBR keeps the Secondary Bus Reset bit set before clearing it.
	// The default 200ms is used by the AMDXIO tool.
	Teardownwait = 200 * time.Millisecond

	pciScanDevices = pci.ScanDevices
	pciDevValid    = (pci.Dev).Valid
	signalNotify   = signal.Notify
	signalStop     = signal.Stop
	signalReset    = signal.Reset
	signalKill     = syscall.Kill
)

// OcpInit initializes the OCP output headers.
func OcpInit(f *os.File, name string, version string, cmdline string) {
	ocpPipe = f
	testRunStart = &ocppb.TestRunStart{
		Name:        name,
		Version:     version,
		CommandLine: cmdline,
	}
	// Initialize the OCP output artifact's sequence number. Default is 0.
	seqNum.Store(int32(0)) // 0  because of the atomicity of the counter.Add(1)
}

// outputArtifact streams artiOut to ocpPipe, the file passed to OcpInit.
func outputArtifact(artiOut *ocppb.OutputArtifact) {
	artiOut.SequenceNumber = int32(seqNum.Add(1))
	artiOut.Timestamp = timestamppb.Now()
	opt := &protojson.MarshalOptions{
		UseProtoNames:   false,
		UseEnumNumbers:  false,
		EmitUnpopulated: false,
		Multiline:       false,
		Indent:          "",
		AllowPartial:    false,
	}
	if data, err := opt.Marshal(artiOut); err != nil {
		log.Errorf("pbj.Marshal(%v) failed: %v", data, err)
	} else {
		ocpPipeLock.Lock()
		ocpPipe.Write(data)
		ocpPipe.WriteString("\n")
		ocpPipeLock.Unlock()
	}
}

// A Linktest has everything needed to test a link.
type Linktest struct {
	Usp, Dsp            pci.Dev
	uspPCIeCapOffset    int32
	dspPCIeCapOffset    int32
	dspSecPCIeCapOffset int32  // Lazily cached Secondary PCIe Extended Cap offset (>= 0x100).
	initialSpeed        uint16 // Link speed recorded before the loop by trainLoop; target for training methods.

	// Wait time related settings.
	reenableWaitAfterDisable time.Duration
	sbrWaitTrainTime         time.Duration // Wait time for SBR to complete training.
	linkStatusPollInterval   time.Duration
	linkUpTimeout            time.Duration
	linkUpStableDelay        time.Duration
	linkDownTimeout          time.Duration
	speedStepTimeout         time.Duration // Timeout for each M_SPEED_STEP step.

	info      string
	Cfg       *pb.LinkTrain
	chks      []*pb.LinkTrain_PciConfigField
	logs      []*pb.LinkTrain_PciConfigField
	recs      []*pb.LinkTrain_PciConfigField
	Pass      bool
	hwinfo    string // OCP hardware_info_id
	seriesID  []string
	seriesCnt []int32
}

// //////////////////////////////////////////////////////////////////////////////
// retrain issues a Link Retrain and polls until the Recovery state completes and the link is back
// in L0 at or above its initial speed.
func (lt *Linktest) retrain() error {
	return lt.retrainLink(false)
}

// retrainWithEQ sets the Perform Equalization bit in the Link Control 3 Register, then issues a
// Link Retrain and polls until equalization and Recovery complete.
func (lt *Linktest) retrainWithEQ() error {
	return lt.retrainLink(true)
}

// retrainLink executes the PCIe Base Specification Link Retrain handshake (optionally requesting
// Link Equalization first):
//  1. Wait for DSP L0 (DL_Active == 1b, Link Training == 0b) before writing control bits.
//  2. Clear Link Bandwidth Management Status (pci.ExpLnkStaBWMgmt, RW1C) when Link Bandwidth
//     Notification Capability (pci.ExpLnkCapLBNC) is supported on the Downstream Port.
//  3. Optionally set Perform Equalization (pci.SecLnkCtl3PerformEQ) in Link Control 3.
//  4. Set Retrain Link (pci.ExpLnkCtlRetrain) in Link Control.
//  5. Poll until hardware signals Recovery completion (BWMGMT == 1b when LBNC is supported,
//     Link Training == 0b, DL_Active == 1b, and USP/DSP link speeds >= lt.initialSpeed).
func (lt *Linktest) retrainLink(withEQ bool) error {
	dsp := lt.Dsp

	var secOffset int32
	if withEQ {
		var err error
		secOffset, err = lt.secPCIeCapOffset()
		if err != nil {
			return err
		}
	}

	if _, err := lt.waitDspL0(); err != nil {
		return err
	}

	lnkctlAddr := lt.dspPCIeCapOffset + pci.ExpLnkCtl
	origLnkctl := pciReadWord(dsp, lnkctlAddr)

	hasLBNC, cleanup := lt.setupLBNC(origLnkctl, lnkctlAddr)
	defer cleanup()

	if withEQ {
		lnkctl3Addr := secOffset + pci.SecLnkCtl3
		lnkctl3Val := pciReadWord(dsp, lnkctl3Addr)
		pciWriteWord(dsp, lnkctl3Addr, lnkctl3Val|pci.SecLnkCtl3PerformEQ)
		log.V(2).Infof("BDF:[%s]: Set Perform Equalization bit (addr 0x%x, val 0x%x)",
			dsp.BDFString(), lnkctl3Addr, lnkctl3Val|pci.SecLnkCtl3PerformEQ)
	}

	lt.setRetrainLink(origLnkctl, pci.ExpLnkCtlBWMIE)

	if !hasLBNC {
		return lt.pollLinkUp(lt.initialSpeed)
	}
	return lt.pollRetrainComplete(lt.initialSpeed)
}

// setupLBNC checks whether the Downstream Port supports Link Bandwidth Notification Capability
// (pci.ExpLnkCapLBNC). When supported, it temporarily masks pci.ExpLnkCtlBWMIE if set, clears
// pci.ExpLnkStaBWMgmt (RW1C), and returns a cleanup callback that clears BWMGMT and restores
// Link Control on return.
func (lt *Linktest) setupLBNC(origLnkctl uint16, lnkctlAddr int32) (hasLBNC bool, cleanup func()) {
	hasLBNC = (pciReadLong(lt.Dsp, lt.dspPCIeCapOffset+pci.ExpLnkCap) & pci.ExpLnkCapLBNC) != 0
	if !hasLBNC {
		return false, func() {}
	}

	cleanup = func() {}
	if (origLnkctl & pci.ExpLnkCtlBWMIE) != 0 {
		// Temporarily mask Link Bandwidth Management Interrupt Enable during retrain so an OS
		// bandwidth-notification ISR cannot clear BWMGMT before polling observes it.
		pciWriteWord(lt.Dsp, lnkctlAddr, origLnkctl&^pci.ExpLnkCtlBWMIE)
		cleanup = func() {
			// Clear BWMGMT (RW1C) before restoring BWMIE so (BWMIE && BWMGMT) does not transition
			// 0 -> 1 on return and trigger a deferred bandwidth-notification ISR during the next
			// retrain iteration.
			pciWriteWord(lt.Dsp, lt.dspPCIeCapOffset+pci.ExpLnkSta, pci.ExpLnkStaBWMgmt)
			pciWriteWord(lt.Dsp, lnkctlAddr, origLnkctl&^pci.ExpLnkCtlRetrain)
		}
	}
	// Write only pci.ExpLnkStaBWMgmt (RW1C) rather than read-modify-writing Link Status so
	// Link Autonomous Bandwidth Status (also RW1C) is not inadvertently cleared.
	pciWriteWord(lt.Dsp, lt.dspPCIeCapOffset+pci.ExpLnkSta, pci.ExpLnkStaBWMgmt)

	return true, cleanup
}

// secondaryBusReset issues a Secondary Bus Reset on a link. It returns true if the link comes up
// within the timeout, and false otherwise.
func (lt *Linktest) secondaryBusReset() error {
	// Record the original state so it can be checked and restored later.
	uspPresetSpeed, err := lt.uspLinkSpeed()
	if err != nil {
		log.Errorf("BDF:[%s]: Failed to read USP link speed, skip this iteration: %v",
			lt.Cfg.GetUspBdf(), err)
		return err
	}
	dspPresetSpeed := lt.dspLinkSpeed()
	if dspPresetSpeed != uspPresetSpeed {
		log.Errorf("BDF:[%s]: Link speed mismatch, skip this iteration (dsp: 0x%x, usp: 0x%x)",
			lt.Cfg.GetUspBdf(), dspPresetSpeed, uspPresetSpeed)
		return &TrainError{
			Code: ErrDspUspSpeedMismatch,
			Message: fmt.Sprintf(
				"Link speed mismatch (dsp: 0x%x, usp: 0x%x)", dspPresetSpeed, uspPresetSpeed),
		}
	}
	origDspBridgeCtrl := pciReadWord(lt.Dsp, pci.RegBridgeCtl)
	if origDspBridgeCtrl&pci.BridgeCtlBusReset != 0 {
		log.Warningf("BDF:[%s]: SBR bit is already set (origDspBridgeCtrl: 0x%x)",
			lt.Cfg.GetUspBdf(), origDspBridgeCtrl)
	}

	// Sets and clears the Secondary Bus Reset bit.
	log.V(2).Infof("BDF:[%s]: Write SBR=1 to PCI_BRIDGE_CONTROL", lt.Cfg.GetUspBdf())
	pciWriteWord(lt.Dsp, pci.RegBridgeCtl, origDspBridgeCtrl|pci.BridgeCtlBusReset)
	newDspBridgeCtrl := pciReadWord(lt.Dsp, pci.RegBridgeCtl) // Read-after-write to ensure effective write.
	if newDspBridgeCtrl&pci.BridgeCtlBusReset == 0 {
		log.Errorf("BDF:[%s]: Failed to set SBR bit (newDspBridgeCtrl: 0x%x, origDspBridgeCtrl: 0x%x)",
			lt.Cfg.GetUspBdf(), newDspBridgeCtrl, origDspBridgeCtrl)
		return &TrainError{
			Code: ErrSetSBRFailed,
			Message: fmt.Sprintf(
				"Failed to set SBR bit (newDspBridgeCtrl: 0x%x, origDspBridgeCtrl: 0x%x)",
				newDspBridgeCtrl, origDspBridgeCtrl),
		}
	}
	log.V(2).Infof("BDF:[%s]: Finished setting SBR bit (newDspBridgeCtrl: 0x%x, origDspBridgeCtrl: 0x%x)",
		lt.Cfg.GetUspBdf(), newDspBridgeCtrl, origDspBridgeCtrl)

	// Wait for a teardown time and clears the Secondary Bus Reset bit.
	time.Sleep(Teardownwait)
	pciWriteWord(lt.Dsp, pci.RegBridgeCtl, origDspBridgeCtrl&^pci.BridgeCtlBusReset)
	newDspBridgeCtrl = pciReadWord(lt.Dsp, pci.RegBridgeCtl) // Read-after-write to ensure effective write.
	if newDspBridgeCtrl&pci.BridgeCtlBusReset != 0 {
		log.Errorf("BDF:[%s]: Failed to clear SBR bit (newDspBridgeCtrl: 0x%x, origDspBridgeCtrl: 0x%x)",
			lt.Cfg.GetUspBdf(), newDspBridgeCtrl, origDspBridgeCtrl)
		return &TrainError{
			Code: ErrSetSBRFailed,
			Message: fmt.Sprintf(
				"Failed to clear SBR bit (newDspBridgeCtrl: 0x%x, origDspBridgeCtrl: 0x%x)",
				newDspBridgeCtrl, origDspBridgeCtrl),
		}
	}
	log.V(2).Infof("BDF:[%s]: Finished clearing SBR bit (newDspBridgeCtrl: 0x%x, origDspBridgeCtrl: 0x%x)",
		lt.Cfg.GetUspBdf(), newDspBridgeCtrl, origDspBridgeCtrl)

	// Wait for the link to come up.
	time.Sleep(lt.sbrWaitTrainTime)

	// Check if the link is already up.
	linkUpState := lt.getLinkUpState()
	if notUpReason := linkNotUpReason(linkUpState, lt.initialSpeed, lt.Cfg.GetUspBdf()); notUpReason != "" {
		return lt.classifyLinkTimeout(linkUpState, fmt.Sprintf("Link is not up after SBR: %s", notUpReason))
	}
	return nil
}

// reenable disables and re-enables a link. It returns true if the link is successfully disabled
// and re-enabled, and false otherwise.
func (lt *Linktest) reenable() error {
	lnkctlAddr := lt.dspPCIeCapOffset + pci.ExpLnkCtl

	// Record the original state so it can be checked and restored later.
	uspPresetSpeed, err := lt.uspLinkSpeed()
	if err != nil {
		log.Errorf("BDF:[%s]: Failed to read USP link speed, skip this iteration: %v",
			lt.Cfg.GetUspBdf(), err)
		return err
	}
	dspPresetSpeed := lt.dspLinkSpeed()
	if dspPresetSpeed != uspPresetSpeed {
		log.Errorf("BDF:[%s]: Link speed mismatch, skip this iteration (dsp: 0x%x, usp: 0x%x)",
			lt.Cfg.GetUspBdf(), dspPresetSpeed, uspPresetSpeed)
		return &TrainError{
			Code: ErrDspUspSpeedMismatch,
			Message: fmt.Sprintf(
				"Link speed mismatch (dsp: 0x%x, usp: 0x%x)", dspPresetSpeed, uspPresetSpeed),
		}
	}
	origLnkCtl := pciReadWord(lt.Dsp, lnkctlAddr)
	if origLnkCtl&pci.ExpLnkCtlDisable != 0 {
		log.Warningf("BDF:[%s]: Link is already disabled, (origLnkCtl: 0x%x)",
			lt.Cfg.GetUspBdf(), origLnkCtl)
	}

	// Disable the link and poll until the link is down.
	log.V(2).Infof("BDF:[%s]: Write Disable=1 to Link Control Register", lt.Cfg.GetUspBdf())
	pciWriteWord(lt.Dsp, lnkctlAddr, origLnkCtl|pci.ExpLnkCtlDisable)
	log.V(2).Infof("BDF:[%s]: Start polling until link is down", lt.Cfg.GetUspBdf())
	lnkDownErr := lt.pollLinkDisabled()
	if lnkDownErr != nil {
		log.Errorf("BDF:[%s]: Link disable failed: %v", lt.Cfg.GetUspBdf(), lnkDownErr)
	} else {
		log.V(2).Infof("BDF:[%s]: Link disabled", lt.Cfg.GetUspBdf())
	}

	// Re-enable the link and poll until the link is up.
	// This should always be done no matter if the link down was successful or not.
	log.V(2).Infof("BDF:[%s]: Write Disable=0 to Link Control Register", lt.Cfg.GetUspBdf())
	pciWriteWord(lt.Dsp, lnkctlAddr, origLnkCtl)
	log.V(2).Infof("BDF:[%s]: Start polling until link is up", lt.Cfg.GetUspBdf())
	lnkUpErr := lt.pollLinkUp(lt.initialSpeed)
	if lnkUpErr != nil {
		log.Errorf("BDF:[%s]: Link re-enable failed (initialSpeed: 0x%x): %v",
			lt.Cfg.GetUspBdf(), lt.initialSpeed, lnkUpErr)
	} else {
		log.V(2).Infof("BDF:[%s]: Link re-enabled (initialSpeed: 0x%x)",
			lt.Cfg.GetUspBdf(), lt.initialSpeed)
	}

	if lnkDownErr != nil {
		return lnkDownErr
	}
	return lnkUpErr
}

// secPCIeCapOffset returns the config-space offset of the DSP's Secondary PCIe Extended Capability
// (0x0019), caching the first successful lookup in lt.dspSecPCIeCapOffset, or
// ErrSecPCIeExtCapNotFound if absent.
func (lt *Linktest) secPCIeCapOffset() (int32, error) {
	if lt.dspSecPCIeCapOffset != 0 {
		return lt.dspSecPCIeCapOffset, nil
	}
	offset, err := pciFindCapability(lt.Dsp, pci.ExtCapIDSecPCIE, pci.CapTypeExtended)
	if err != nil {
		log.Errorf("BDF:[%s]: failed to find Secondary PCIe Extended Cap: %v", lt.Dsp.BDFString(), err)
		return 0, &TrainError{Code: ErrSecPCIeExtCapNotFound, Message: err.Error()}
	}
	lt.dspSecPCIeCapOffset = offset
	return offset, nil
}

// eqControl holds the DSP Link Control 3 Register address and entry value when M_SPEED_STEP drives
// Perform Equalization. A zero lnkctl3Addr means EQ control is inactive for the iteration.
type eqControl struct {
	lnkctl3Addr int32
	orig        uint16
}

func isUnreachableWord(val uint16) bool {
	return isUnreachableRead(pb.LinkTrain_PciConfigField_UINT16, uint32(val))
}

func (lt *Linktest) initEQControl() (eqControl, error) {
	secOffset, err := lt.secPCIeCapOffset()
	if err != nil {
		return eqControl{}, err
	}
	addr := secOffset + pci.SecLnkCtl3
	orig := pciReadWord(lt.Dsp, addr)
	if isUnreachableWord(orig) {
		return eqControl{}, &TrainError{
			Code:    ErrLinkDown,
			Message: fmt.Sprintf("DSP Link Control 3 at 0x%x read 0x%04x", addr, orig),
		}
	}
	if orig&pci.SecLnkCtl3PerformEQ != 0 {
		log.Warningf("BDF:[%s]: Perform Equalization is already set on entry (addr 0x%x, val 0x%04x)",
			lt.Cfg.GetUspBdf(), addr, orig)
	}
	return eqControl{lnkctl3Addr: addr, orig: orig}, nil
}

func (lt *Linktest) writePerformEQ(addr int32, enable bool) error {
	cur := pciReadWord(lt.Dsp, addr)
	if isUnreachableWord(cur) {
		return &TrainError{
			Code:    ErrLinkDown,
			Message: fmt.Sprintf("DSP Link Control 3 at 0x%x read 0x%04x", addr, cur),
		}
	}
	if enable {
		pciWriteWord(lt.Dsp, addr, cur|pci.SecLnkCtl3PerformEQ)
	} else if cur&pci.SecLnkCtl3PerformEQ != 0 {
		pciWriteWord(lt.Dsp, addr, cur&^pci.SecLnkCtl3PerformEQ)
	}
	return nil
}

func (lt *Linktest) restorePerformEQ(eq eqControl) {
	cur := pciReadWord(lt.Dsp, eq.lnkctl3Addr)
	if isUnreachableWord(cur) {
		return
	}
	want := (cur &^ pci.SecLnkCtl3PerformEQ) | (eq.orig & pci.SecLnkCtl3PerformEQ)
	if cur != want {
		pciWriteWord(lt.Dsp, eq.lnkctl3Addr, want)
	}
}

// speedStep steps the link through the Target Link Speeds in lt.Cfg.GetSpeedStep().GetSpeeds().
// For each step it writes the Target Link Speed in the DSP's Link Control 2 Register, sets Retrain
// Link, and polls until the link is back in L0 at that speed. When perform_eq is unset or true and
// at least one supported step is >= minEQSpeed, it also sets Perform Equalization before steps >=
// minEQSpeed and clears it before steps < minEQSpeed and before any restore retrain. A speed change
// goes through Recovery with the Data Link Layer up, so only the DSP is written: the endpoint is
// not reset and needs no recovery.
//
// On return, including on error, the DSP's original Link Control 2 Register value (and original
// Perform Equalization bit in Link Control 3, when managed) is restored, and the link is retrained
// back to lt.initialSpeed if it is not already there.
func (lt *Linktest) speedStep() (err error) {
	dspLnkSta, err := lt.waitDspL0()
	if err != nil {
		return err
	}
	if err := lt.validateCXLSpeedSteps(lt.Cfg.GetSpeedStep().GetSpeeds()); err != nil {
		return err
	}
	startSpeed := dspLnkSta & pci.ExpLnkStaSpeedMask
	lnkctl2Addr := lt.dspPCIeCapOffset + pci.ExpLnkCtl2
	origLnkctl2 := pciReadWord(lt.Dsp, lnkctl2Addr)

	// Checks every step before anything is written, so that an untrainable step fails the
	// iteration without leaving the link at a lower speed.
	steps, err := lt.supportedSpeedSteps(startSpeed)
	if err != nil {
		return err
	}
	var eq eqControl
	if speedStepPerformEQ(lt.Cfg.GetSpeedStep()) && slices.ContainsFunc(steps, func(s uint16) bool { return s >= minEQSpeed }) {
		eq, err = lt.initEQControl()
		if err != nil {
			return err
		}
	}

	defer func() {
		if restoreErr := lt.restoreTargetSpeed(origLnkctl2, lt.initialSpeed, eq, isLinkDown(err)); restoreErr != nil {
			err = errors.Join(err, restoreErr)
		}
	}()

	for _, step := range steps {
		if err := lt.retrainToSpeed(step, eq); err != nil {
			return err
		}
	}
	return nil
}

// supportedSpeedSteps returns the speed steps of lt.Cfg that are in the Supported Link Speeds
// Vector of both ends of the link, in order. A step that either end does not support is skipped
// with a warning.
//
// It returns an error if either end has no Supported Link Speeds Vector, if no step is supported,
// or if a step does not change the link speed, because its retrain could not be observed.
func (lt *Linktest) supportedSpeedSteps(startSpeed uint16) ([]uint16, error) {
	dspSpeeds, err := supportedLinkSpeeds(lt.Dsp, lt.dspPCIeCapOffset)
	if err != nil {
		return nil, err
	}
	uspSpeeds, err := supportedLinkSpeeds(lt.Usp, lt.uspPCIeCapOffset)
	if err != nil {
		return nil, err
	}
	var steps []uint16
	prev := startSpeed
	for _, step := range lt.Cfg.GetSpeedStep().GetSpeeds() {
		if !dspSpeeds[step] || !uspSpeeds[step] {
			log.Warningf("BDF:[%s]: Skipping speed step 0x%x, which is not in the Supported Link Speeds "+
				"Vector of both ends of the link (DSP: %v, USP: %v)", lt.Cfg.GetUspBdf(), step,
				slices.Sorted(maps.Keys(dspSpeeds)), slices.Sorted(maps.Keys(uspSpeeds)))
			continue
		}
		// Every supported speed is a Supported Link Speeds Vector bit position, so it fits.
		speed := uint16(step)
		if speed == prev {
			return nil, &TrainError{Code: ErrInvalidSpeedStep, Message: fmt.Sprintf(
				"speed step 0x%x does not change the link speed 0x%x, so its retrain cannot be observed",
				speed, prev)}
		}
		steps = append(steps, speed)
		prev = speed
	}
	if len(steps) == 0 {
		return nil, &TrainError{Code: ErrInvalidSpeedStep, Message: fmt.Sprintf(
			"none of the speed steps %v is supported by both ends of the link (DSP: %v, USP: %v)",
			lt.Cfg.GetSpeedStep().GetSpeeds(), slices.Sorted(maps.Keys(dspSpeeds)),
			slices.Sorted(maps.Keys(uspSpeeds)))}
	}
	return steps, nil
}

// setRetrainLink sets Retrain Link in the DSP's Link Control Register, whose current value is
// lnkctl, with the bits in clear cleared.
func (lt *Linktest) setRetrainLink(lnkctl, clear uint16) {
	pciWriteWord(lt.Dsp, lt.dspPCIeCapOffset+pci.ExpLnkCtl, (lnkctl&^clear)|pci.ExpLnkCtlRetrain)
}

// retrainToSpeed sets the DSP's Target Link Speed to speed, updates Perform Equalization when eq
// is active, sets Retrain Link, and polls until both ends of the link are in L0 at speed, within
// lt.speedStepTimeout.
func (lt *Linktest) retrainToSpeed(speed uint16, eq eqControl) error {
	if _, err := lt.waitDspL0(); err != nil {
		return err
	}
	lnkctl2Addr := lt.dspPCIeCapOffset + pci.ExpLnkCtl2
	lnkctl2 := pciReadWord(lt.Dsp, lnkctl2Addr)
	pciWriteWord(lt.Dsp, lnkctl2Addr, (lnkctl2&^pci.ExpLnkCtl2TargetSpeedMask)|speed)
	if eq.lnkctl3Addr != 0 {
		if err := lt.writePerformEQ(eq.lnkctl3Addr, speed >= minEQSpeed); err != nil {
			return err
		}
	}

	lnkctl := pciReadWord(lt.Dsp, lt.dspPCIeCapOffset+pci.ExpLnkCtl)
	start := time.Now()
	lt.setRetrainLink(lnkctl, 0)
	err := lt.pollLinkSpeed(speed, false, lt.speedStepTimeout)
	log.V(1).Infof("BDF:[%s]: Speed step to 0x%x took %v (err: %v)", lt.Cfg.GetUspBdf(), speed, time.Since(start), err)
	if err == nil && eq.lnkctl3Addr != 0 && speed >= minEQSpeed && bool(log.V(1)) {
		if cur := pciReadWord(lt.Dsp, eq.lnkctl3Addr); !isUnreachableWord(cur) && cur&pci.SecLnkCtl3PerformEQ != 0 {
			log.Infof("BDF:[%s]: Perform Equalization remained set after speed step to 0x%x (addr 0x%x, val 0x%04x)",
				lt.Cfg.GetUspBdf(), speed, eq.lnkctl3Addr, cur)
		}
	}
	return err
}

// restoreTargetSpeed writes origLnkctl2 back to the DSP's Link Control 2 Register. If the link is
// then not at targetSpeed, e.g. because a speed step failed or the link entered the iteration
// downtrained, it retrains the link and polls until it is back at or above targetSpeed. When eq is
// active, it clears Perform Equalization after waitDspL0 and before any restore retrain, and
// restores the original Perform Equalization bit on exit (preserving unrelated bits and skipping
// unreachable all-ones reads).
//
// It does not retrain if the link is down, as known from linkDown or from the USP's Link Status
// reading all ones, because there is nothing to retrain and polling would only wait for the full
// timeout.
func (lt *Linktest) restoreTargetSpeed(origLnkctl2, targetSpeed uint16, eq eqControl, linkDown bool) error {
	if eq.lnkctl3Addr != 0 {
		defer lt.restorePerformEQ(eq)
	}
	pciWriteWord(lt.Dsp, lt.dspPCIeCapOffset+pci.ExpLnkCtl2, origLnkctl2)
	if linkDown {
		return nil
	}
	dspLnkSta, err := lt.waitDspL0()
	if err != nil {
		return fmt.Errorf("failed to restore the link speed: %w", err)
	}
	if usplnksta := pciReadWord(lt.Usp, lt.uspPCIeCapOffset+pci.ExpLnkSta); usplnksta == lnkdownUspLnkSta {
		return &TrainError{Code: ErrLinkDown, Message: fmt.Sprintf(
			"failed to restore the link speed: USP Link Status is 0x%04x", usplnksta)}
	}
	dspSpeed := dspLnkSta & pci.ExpLnkStaSpeedMask
	if dspSpeed == targetSpeed {
		return nil
	}
	log.Warningf("BDF:[%s]: Link speed is 0x%x after the speed steps, retraining back to 0x%x",
		lt.Cfg.GetUspBdf(), dspSpeed, targetSpeed)
	if eq.lnkctl3Addr != 0 {
		if err := lt.writePerformEQ(eq.lnkctl3Addr, false); err != nil {
			return fmt.Errorf("failed to restore the link speed: %w", err)
		}
	}
	lt.setRetrainLink(pciReadWord(lt.Dsp, lt.dspPCIeCapOffset+pci.ExpLnkCtl), 0)
	if err := lt.pollLinkSpeed(targetSpeed, true, lt.linkUpTimeout); err != nil {
		return fmt.Errorf("failed to restore the link speed: %w", err)
	}
	return nil
}

// supportedLinkSpeeds returns the Target Link Speeds that a port supports, as a set read from the
// Supported Link Speeds Vector (SLSV) in its Link Capabilities 2 Register. Every speed in the set
// is at least 1.
//
// It returns ErrNoSupportedLinkSpeeds if the vector is 0, which only a port compliant with PCIe 2.1
// or earlier reports.
//
// See PCIe Spec 6.4 Ch. 7.5.3.18 Link Capabilities 2 Register.
func supportedLinkSpeeds(dev pci.Dev, capOffset int32) (map[int32]bool, error) {
	lnkcap2 := pciReadLong(dev, capOffset+pci.ExpLnkCap2)
	if isUnreachableRead(pb.LinkTrain_PciConfigField_UINT32, lnkcap2) {
		return nil, &TrainError{Code: ErrLinkDown, Message: fmt.Sprintf(
			"device %s Link Capabilities 2 read 0x%08x", devBDF(dev), lnkcap2)}
	}
	// slsv is the Supported Link Speeds Vector, where bit n set means the Target Link Speed n+1 is
	// supported.
	slsv := pci.ExpLnkCap2Speed(lnkcap2)
	if slsv == 0 {
		return nil, &TrainError{Code: ErrNoSupportedLinkSpeeds, Message: fmt.Sprintf(
			"device %s has no Supported Link Speeds Vector (Link Capabilities 2: 0x%08x)", devBDF(dev), lnkcap2)}
	}
	speeds := make(map[int32]bool)
	for n := int32(0); slsv>>n != 0; n++ {
		if slsv>>n&1 != 0 {
			speeds[n+1] = true
		}
	}
	return speeds, nil
}

// dspLinkSpeed returns the current link speed of the DSP.
func (lt *Linktest) dspLinkSpeed() uint16 {
	staVal := pciReadWord(lt.Dsp, lt.dspPCIeCapOffset+pci.ExpLnkSta)
	speed := staVal & pci.ExpLnkStaSpeedMask
	return speed
}

// uspLinkSpeed returns the current link speed of the USP after waiting for the DSP to enter L0.
// Returns ErrLinkDown if DSP Link Status is unreachable or DL_Active=0, or if USP Link Status is
// 0xffff; returns ErrLinkUpTimeout if DSP remains stuck in Link Training with DL_Active=1.
func (lt *Linktest) uspLinkSpeed() (uint16, error) {
	if _, err := lt.waitDspL0(); err != nil {
		return 0, err
	}
	staVal := pciReadWord(lt.Usp, lt.uspPCIeCapOffset+pci.ExpLnkSta)
	if staVal == lnkdownUspLnkSta {
		return 0, &TrainError{Code: ErrLinkDown, Message: "Failed to read USP link speed due to 0xffff"}
	}
	return (staVal & pci.ExpLnkStaSpeedMask), nil
}

var (
	pciReadByte       = pci.ReadByte
	pciReadWord       = pci.ReadWord
	pciReadLong       = pci.ReadLong
	pciWriteByte      = pci.WriteByte
	pciWriteWord      = pci.WriteWord
	pciWriteLong      = pci.WriteLong
	pciFindCapability = pci.FindCapability
	findDSP           = (pci.Dev).FindDSP
)

func devBDF(dev pci.Dev) string {
	if !dev.Valid() {
		return "none"
	}
	return dev.BDFString()
}

// getPCIeCapOffset scans the PCI capability linked list for PCIe CAP.
// Refers to PCI Express Base Specification, Rev. 6.4, Section 7.5.1.1.11.
var getPCIeCapOffset = func(dev pci.Dev) (int32, *TrainError) {
	const (
		capabilityStart = pci.RegCapPtr
		capabilityMask  = 0x00FF
		addrMask        = 0x00FC
		nextPos         = 8
	)
	// Tracks if a loop occur in the linked list.
	var been [pci.ConfigSpaceSize]bool
	for addr := int32(pciReadByte(dev, capabilityStart)); addr != 0; {
		if addr&3 != 0 {
			return 0, &TrainError{Code: ErrCapChainUnaligned,
				Message: fmt.Sprintf("Capability chain broken at 0x%x on device %s (unaligned pointer)", addr, devBDF(dev))}
		}
		hdr := pciReadWord(dev, addr)
		if hdr == 0xFFFF {
			return 0, &TrainError{Code: ErrLinkDown,
				Message: fmt.Sprintf("Capability chain broken at 0x%x on device %s (read 0xFFFF)", addr, devBDF(dev))}
		}
		if (hdr & capabilityMask) == pci.CapIDExp {
			return addr, nil
		}
		been[addr] = true
		addr = int32((hdr >> nextPos) & addrMask)
		if been[addr] {
			return 0, &TrainError{Code: ErrCapChainLoop,
				Message: fmt.Sprintf("Capability chain loops at 0x%x on device %s", addr, devBDF(dev))}
		}
	}
	return 0, &TrainError{Code: ErrPCIeCapNotFound,
		Message: fmt.Sprintf("PCIe capability header not found on device %s", devBDF(dev))}
}

// walkPCIeExtCaps traverses the PCIe extended capability linked list starting at PcieExtCapStart,
// invoking visit for each valid entry until visit returns stop=true or an error.
// Refers to PCIe Base Specification 6.4 Chapter 7.6.1.
func walkPCIeExtCaps(dev pci.Dev, visit func(addr int32, capID uint16) (bool, error)) error {
	var been [pci.ExtConfigSpaceSize]bool
	// PCIe Extended Capability header is 32 bits (4 bytes).
	//   - Bits 15:0: PCIe Extended Capability ID.
	//   - Bits 19:16: Capability Version.
	//   - Bits 31:20: Next PCIe Extended Capability Pointer.
	for addr := int32(PcieExtCapStart); addr != 0; {
		if addr&0b11 != 0 {
			return &TrainError{
				Code:    ErrCapChainUnaligned,
				Message: fmt.Sprintf("Capability chain broken at 0x%x on device %s (unaligned pointer)", addr, devBDF(dev)),
			}
		}
		hdr := pciReadLong(dev, addr)
		if hdr == 0xFFFFFFFF {
			return &TrainError{
				Code:    ErrLinkDown,
				Message: fmt.Sprintf("Capability chain broken at 0x%x on device %s (read 0xFFFFFFFF)", addr, devBDF(dev)),
			}
		}
		stop, err := visit(addr, uint16(hdr&0xFFFF))
		if err != nil {
			return err
		}
		if stop {
			return nil
		}
		been[addr] = true
		nextOffset := int32((hdr >> 20) & 0xFFF)
		if nextOffset == 0 {
			break // End of the extended capability linked list.
		}
		if nextOffset < PcieExtCapStart || nextOffset >= pci.ExtConfigSpaceSize {
			return fmt.Errorf("Capability chain broken at 0x%x on device %s (offset out of range [0x%x, 0x%x))",
				nextOffset, devBDF(dev), PcieExtCapStart, pci.ExtConfigSpaceSize)
		}
		if been[nextOffset] {
			return &TrainError{
				Code:    ErrCapChainLoop,
				Message: fmt.Sprintf("Capability chain loops at 0x%x on device %s", nextOffset, devBDF(dev)),
			}
		}
		addr = nextOffset
	}
	return nil
}

// getPCIeExtCapOffset scans the PCIe extended capability linked list for the specified Extended Capability ID.
// Refers to PCIe Base Specification 6.4 Chapter 9.4.
//
// Returns address 0 to indicate the ext capability is not in the linked list.
var getPCIeExtCapOffset = func(dev pci.Dev, wantExtCapID uint16) (int32, error) {
	var found int32
	if err := walkPCIeExtCaps(dev, func(addr int32, capID uint16) (bool, error) {
		if capID == wantExtCapID {
			found = addr
			return true, nil
		}
		return false, nil
	}); err != nil {
		return 0, err
	}
	return found, nil
}

// findCXLFlexBusDVSEC scans all PCIe DVSEC (0x0023) extended capabilities on dev and returns the
// config-space offset of the CXL Flex Bus Port DVSEC (Vendor ID 0x1e98, DVSEC ID 0x0007, length
// >= 0x10), or 0 if absent.
func findCXLFlexBusDVSEC(dev pci.Dev) (int32, error) {
	var found int32
	err := walkPCIeExtCaps(dev, func(addr int32, capID uint16) (bool, error) {
		// Step 1: Skip non-DVSEC capabilities and verify the 10-byte DVSEC header fits in 4 KiB
		// extended config space.
		if capID != pci.ExtCapIDDVSEC {
			return false, nil
		}
		if addr+pci.DVSECHeader2+2 > pci.ExtConfigSpaceSize {
			return false, fmt.Errorf("DVSEC at 0x%x on device %s exceeds extended config space", addr, devBDF(dev))
		}

		// Step 2: Read DVSEC Header 1 (+0x04), fail closed on 0xFFFFFFFF (ErrLinkDown), filter by
		// CXL Vendor ID (0x1e98), and check dvsecLen >= pci.DVSECMinHeaderLen.
		hdr1 := pciReadLong(dev, addr+pci.DVSECHeader1)
		if hdr1 == 0xFFFFFFFF {
			return false, &TrainError{
				Code:    ErrLinkDown,
				Message: fmt.Sprintf("DVSEC header 1 at 0x%x on device %s read 0xFFFFFFFF", addr+pci.DVSECHeader1, devBDF(dev)),
			}
		}
		if uint16(hdr1&0xFFFF) != cxlDVSECVendorID {
			return false, nil
		}
		dvsecLen := uint16((hdr1 >> 20) & 0xFFF)
		if dvsecLen < pci.DVSECMinHeaderLen {
			return false, fmt.Errorf("CXL DVSEC at 0x%x on device %s has truncated length 0x%x (need >= 0x%x)",
				addr, devBDF(dev), dvsecLen, pci.DVSECMinHeaderLen)
		}

		// Step 3: Read DVSEC Header 2 (+0x08), fail closed on 0xFFFF (ErrLinkDown), and match CXL
		// Flex Bus Port DVSEC ID (0x0007).
		dvsecID := pciReadWord(dev, addr+pci.DVSECHeader2)
		if isUnreachableWord(dvsecID) {
			return false, &TrainError{
				Code:    ErrLinkDown,
				Message: fmt.Sprintf("DVSEC header 2 at 0x%x on device %s read 0x%04x", addr+pci.DVSECHeader2, devBDF(dev), dvsecID),
			}
		}
		if dvsecID != cxlFlexBusPortDVSECID {
			return false, nil
		}

		// Step 4: Verify Flex Bus Port DVSEC length (>= 0x10) and extended config-space bounds
		// cover FBSta (+0x0e).
		if dvsecLen < cxlFlexBusMinLen {
			return false, fmt.Errorf("CXL Flex Bus Port DVSEC at 0x%x on device %s has truncated length 0x%x (need >= 0x%x)",
				addr, devBDF(dev), dvsecLen, cxlFlexBusMinLen)
		}
		if addr+int32(cxlFlexBusMinLen) > pci.ExtConfigSpaceSize {
			return false, fmt.Errorf("CXL Flex Bus Port DVSEC at 0x%x on device %s exceeds extended config space", addr, devBDF(dev))
		}
		found = addr
		return true, nil
	})
	if err != nil {
		return 0, err
	}
	return found, nil
}

// getSriovCapOffset scans the PCIe extended capability linked list for the SR-IOV Extended Capability.
// Refers to PCIe Base Specification 6.4 Chapter 9.4.
var getSriovCapOffset = func(dev pci.Dev) (int32, error) {
	return getPCIeExtCapOffset(dev, pci.ExtCapIDSRIOV)
}

// ReadLinkTrainProto reads a LinkTrain message (ltt.proto) in text format from fn.
func ReadLinkTrainProto(fn string) (*pb.LinkTrain, error) {
	cfgfn = fn
	// os.ReadFile returns a byte slice of the file contents and an error (which may be nil).
	data, err := os.ReadFile(fn)
	if err != nil {
		return nil, err
	}
	// Allocates a new LinkTrain to hold the deserialized proto.
	cfgpb := &pb.LinkTrain{}
	if err := prototext.Unmarshal(data, cfgpb); err != nil {
		return nil, err
	}
	return cfgpb, nil
}

// Filters a list of PciConfigField by its State. It's used to split the list
// into checkers and loggers.
func filterFields(fields []*pb.LinkTrain_PciConfigField,
	e pb.LinkTrain_PciConfigField_StateEnum) []*pb.LinkTrain_PciConfigField {
	subset := make([]*pb.LinkTrain_PciConfigField, len(fields))[:0]
	for _, f := range fields {
		if f.GetState() == e {
			subset = append(subset, f)
		}
	}
	return subset
}

func extendLinkTrainFields(dev pci.Dev, cfg *pb.LinkTrain, uspPCIeCapOffset int32) error {
	if cfg.GetRecoverPciConfigSpaceHeader() {
		// The PCI-Compatible Config Space Header (Spec 7.5.1.1) is always the first 64 (0x40) bytes.
		for offset := uint32(0); offset < 0x40; offset += 4 {
			cfg.Field = append(cfg.Field, &pb.LinkTrain_PciConfigField{
				Name:  fmt.Sprintf("BaseConfigDword%02X", offset),
				State: pb.LinkTrain_PciConfigField_S_RECOVER,
				Addr:  offset,
				Size:  pb.LinkTrain_PciConfigField_UINT32,
				Mask:  0xFFFFFFFF,
			})
		}
	}

	if cfg.GetRecoverPcieCapCtrlRegs() {
		ctrlOffsets := []struct {
			name   string
			offset int32
		}{
			{"PcieDeviceControl", pci.ExpDevCtl},
			{"PcieLinkControl", pci.ExpLnkCtl},
			{"PcieSlotControl", pci.ExpSltCtl},
			{"PcieRootControl", pci.ExpRtCtl},
			{"PcieDeviceControl2", pci.ExpDevCtl2},
			{"PcieLinkControl2", pci.ExpLnkCtl2},
			{"PcieSlotControl2", pci.ExpSltCtl2},
		}
		for _, reg := range ctrlOffsets {
			cfg.Field = append(cfg.Field, &pb.LinkTrain_PciConfigField{
				Name:  reg.name,
				State: pb.LinkTrain_PciConfigField_S_RECOVER,
				Addr:  uint32(uspPCIeCapOffset + reg.offset),
				Size:  pb.LinkTrain_PciConfigField_UINT16,
				Mask:  0xFFFF,
			})
		}
	}

	if cfg.GetRecoverSriovCapRegs() {
		sriovOffset, err := getSriovCapOffset(dev)
		if err != nil {
			return fmt.Errorf("failed to get SR-IOV Extended Capability Structure's start offset on device %s: %w", devBDF(dev), err)
		}
		if sriovOffset != 0 {
			// PCIe Base Spec 6.4 Ch 9.4: SR-IOV Extended Capability has 16 DWORDs (64 bytes, 0x00 to 0x3C).
			for i := uint32(0); i < 16; i++ {
				offset := i * 4
				cfg.Field = append(cfg.Field, &pb.LinkTrain_PciConfigField{
					Name:  fmt.Sprintf("SRIOVCapDword%02X", offset),
					State: pb.LinkTrain_PciConfigField_S_RECOVER,
					Addr:  uint32(sriovOffset) + offset,
					Size:  pb.LinkTrain_PciConfigField_UINT32,
					Mask:  0xFFFFFFFF,
				})
			}
		}
	}

	return nil
}

// matchID reports whether a PCI ID matches want. A nil want is a wildcard.
func matchID(want *uint32, got uint16) bool {
	return want == nil || *want == uint32(got)
}

// matchIDs reports whether a PCI ID matches any entry in want. An empty want is
// a wildcard.
func matchIDs(want []uint32, got uint16) bool {
	return len(want) == 0 || slices.Contains(want, uint32(got))
}

// matchBDF reports whether the device is one of bdfs. An empty bdfs is a
// wildcard. BDFs are compared numerically, so e.g. "0000:B8:00.0" matches the
// device 0000:b8:00.0. Malformed BDFs, which validateLinkTarget rejects before
// the scan, never match.
func matchBDF(bdfs []string, d pci.PCIDevInfo) bool {
	if len(bdfs) == 0 {
		return true
	}
	for _, bdf := range bdfs {
		domain, bus, dev, fn, err := pci.ParseBDF(bdf)
		if err != nil {
			log.Warningf("Failed to parse BDF %q: %v", bdf, err)
			continue
		}
		if domain == int(d.Domain) && bus == int(d.Bus) && dev == int(d.Dev) && fn == int(d.Func) {
			return true
		}
	}
	return false
}

// validateLinkTarget returns an error if the link target sets no filter field
// and does not set all_links, so that a spec that lost its filters fails the
// test instead of silently training every link, if a device ID list contains 0,
// or if any BDF in the link target is malformed, so that a typo fails the test
// instead of silently matching nothing. A nil target sets no filter field.
func validateLinkTarget(target *pb.PcieLinkTarget) error {
	hasFilter := target != nil &&
		(target.UspVendorId != nil || len(target.GetUspDeviceIds()) > 0 || len(target.GetUspBdfs()) > 0 ||
			target.DspVendorId != nil || len(target.GetDspDeviceIds()) > 0 || len(target.GetDspBdfs()) > 0)
	if !hasFilter && !target.GetAllLinks() {
		return errors.New("link_target sets no filter field (usp_vendor_id, usp_device_ids, usp_bdfs, dsp_vendor_id, dsp_device_ids or dsp_bdfs) and all_links is not true; refusing to train every link")
	}
	if slices.Contains(target.GetUspDeviceIds(), 0) {
		return errors.New("usp_device_ids in link_target must not contain 0")
	}
	if slices.Contains(target.GetDspDeviceIds(), 0) {
		return errors.New("dsp_device_ids in link_target must not contain 0")
	}
	for _, bdf := range slices.Concat(target.GetUspBdfs(), target.GetDspBdfs()) {
		if _, _, _, _, err := pci.ParseBDF(bdf); err != nil {
			return fmt.Errorf("malformed BDF %q in link_target: %w", bdf, err)
		}
	}
	return nil
}

// validateSpeedSteps returns an error if speed_step is set for a method other than M_SPEED_STEP, or
// if M_SPEED_STEP has no speeds, a negative timeout_ms, a step below 1, or a step that repeats the
// previous one, which would retrain without an observable speed change. Whether the link supports
// a step is only known from its Supported Link Speeds Vector, which speedStep checks.
func validateSpeedSteps(cfg *pb.LinkTrain) error {
	sc := cfg.GetSpeedStep()
	if cfg.GetMethod() != pb.LinkTrain_M_SPEED_STEP {
		if sc != nil {
			return fmt.Errorf("speed_step is only used by M_SPEED_STEP, not %s", cfg.GetMethod())
		}
		return nil
	}
	steps := sc.GetSpeeds()
	if len(steps) == 0 {
		return errors.New("M_SPEED_STEP requires speed_step.speeds")
	}
	if sc.GetTimeoutMs() < 0 {
		return fmt.Errorf("speed_step.timeout_ms = %d must not be negative", sc.GetTimeoutMs())
	}
	for i, step := range steps {
		if step < 1 {
			return fmt.Errorf("speed_step.speeds[%d] = %d is not a Target Link Speed, which starts at 1", i, step)
		}
		if i > 0 && step == steps[i-1] {
			return fmt.Errorf("speed_step.speeds[%d] = %d repeats the previous step, so its retrain cannot be observed", i, step)
		}
	}
	return nil
}

// speedStepPerformEQ reports whether M_SPEED_STEP requests Link Equalization (true when unset).
func speedStepPerformEQ(cfg *pb.LinkTrain_SpeedStepConfig) bool {
	return cfg == nil || cfg.PerformEq == nil || cfg.GetPerformEq()
}

// speedStepTimeout returns the M_SPEED_STEP per-step timeout of cfg, or the default for its
// perform_eq setting if unset or zero.
func speedStepTimeout(cfg *pb.LinkTrain) time.Duration {
	sc := cfg.GetSpeedStep()
	if ms := sc.GetTimeoutMs(); ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	if speedStepPerformEQ(sc) {
		return defaultSpeedStepEQTimeout
	}
	return defaultSpeedStepTimeout
}

func portBDF(dev pci.Dev, fallback string) string {
	if dev.Valid() {
		return dev.BDFString()
	}
	if fallback != "" {
		return fallback
	}
	return "none"
}

// speedStepBelowCXLMin returns the first step in steps below Gen 3 (8.0 GT/s), or (0, false) if
// none is below Gen 3 (including when steps is empty).
func speedStepBelowCXLMin(steps []int32) (int32, bool) {
	for _, step := range steps {
		if step < cxlMinSpeedStep {
			return step, true
		}
	}
	return 0, false
}

// checkPortActiveCXL inspects dev's CXL Flex Bus Port DVSEC (0x1e98:0x0007) and reports whether
// CXL.cache, CXL.io, or CXL.mem is enabled (FBSta[2:0] != 0).
func checkPortActiveCXL(dev pci.Dev, role, bdf string) (bool, uint16, error) {
	dvsecOff, err := findCXLFlexBusDVSEC(dev)
	if err != nil {
		return false, 0, fmt.Errorf("%s %s CXL Flex Bus Port DVSEC scan failed: %w", role, bdf, err)
	}
	if dvsecOff == 0 {
		return false, 0, nil
	}
	fbSta := pciReadWord(dev, dvsecOff+cxlFlexBusStatusOffset)
	if isUnreachableWord(fbSta) {
		return false, fbSta, &TrainError{
			Code:    ErrLinkDown,
			Message: fmt.Sprintf("%s %s CXL Flex Bus Port Status at 0x%x read 0x%04x", role, bdf, dvsecOff+cxlFlexBusStatusOffset, fbSta),
		}
	}
	return fbSta&cxlFlexBusActiveMask != 0, fbSta, nil
}

// validateCXLSpeedSteps rejects M_SPEED_STEP steps below Gen 3 on active CXL links (DSP or USP).
// It inspects the local DSP first, then waits for DSP L0 before crossing the link to scan USP
// extended config space.
func (lt *Linktest) validateCXLSpeedSteps(steps []int32) error {
	badStep, needsCheck := speedStepBelowCXLMin(steps)
	if !needsCheck {
		return nil
	}
	stepDesc := fmt.Sprintf("step %d (Gen %d < Gen 3)", badStep, badStep)
	checkPort := func(dev pci.Dev, role, bdf string) error {
		active, fbSta, err := checkPortActiveCXL(dev, role, bdf)
		if err != nil {
			return err
		}
		if active {
			return &TrainError{
				Code: ErrInvalidSpeedStep,
				Message: fmt.Sprintf("%s %s is an active CXL port (FBSta=0x%04x); M_SPEED_STEP %s is unsupported below Gen 3 (8.0 GT/s)",
					role, bdf, fbSta, stepDesc),
			}
		}
		return nil
	}
	if err := checkPort(lt.Dsp, "DSP", portBDF(lt.Dsp, lt.Cfg.GetDspBdf())); err != nil {
		return err
	}
	if _, err := lt.waitDspL0(); err != nil {
		return err
	}
	return checkPort(lt.Usp, "USP", portBDF(lt.Usp, lt.Cfg.GetUspBdf()))
}

func validateLinksCXLSpeedSteps(links []*Linktest, steps []int32) error {
	for _, lt := range links {
		if err := lt.validateCXLSpeedSteps(steps); err != nil {
			return err
		}
	}
	return nil
}

// ctoSpec maps a proto CompletionTimeout enum to its DevCtl2[3:0] encoding and
// required DevCap2[3:0] range bit (PCIe 6.4 Sec. 7.5.3.15-16).
type ctoSpec struct {
	regVal uint16
	capBit uint32
}

var ctoSpecs = map[pb.LinkTrain_CompletionTimeout]ctoSpec{
	pb.LinkTrain_CTO_US50_TO_US100:    {regVal: 0x1, capBit: 1 << 0}, // Range A
	pb.LinkTrain_CTO_MS1_TO_MS10:      {regVal: 0x2, capBit: 1 << 0}, // Range A
	pb.LinkTrain_CTO_MS16_TO_MS55:     {regVal: 0x5, capBit: 1 << 1}, // Range B
	pb.LinkTrain_CTO_MS65_TO_MS210:    {regVal: 0x6, capBit: 1 << 1}, // Range B
	pb.LinkTrain_CTO_MS260_TO_MS900:   {regVal: 0x9, capBit: 1 << 2}, // Range C
	pb.LinkTrain_CTO_MS1000_TO_MS3500: {regVal: 0xa, capBit: 1 << 2}, // Range C
	pb.LinkTrain_CTO_S4_TO_S13:        {regVal: 0xd, capBit: 1 << 3}, // Range D
	pb.LinkTrain_CTO_S17_TO_S64:       {regVal: 0xe, capBit: 1 << 3}, // Range D
}

// validateCompletionTimeout validates cfg.GetCompletionTimeout() and method compatibility.
func validateCompletionTimeout(cfg *pb.LinkTrain) (ctoSpec, bool, error) {
	cto := cfg.GetCompletionTimeout()
	if cto == pb.LinkTrain_CTO_UNSPECIFIED {
		return ctoSpec{}, false, nil
	}
	spec, ok := ctoSpecs[cto]
	if !ok {
		return ctoSpec{}, false, fmt.Errorf("unsupported completion_timeout value %v", cto)
	}
	switch m := cfg.GetMethod(); m {
	case pb.LinkTrain_M_RETRAIN_DEFAULT, pb.LinkTrain_M_RETRAIN_WITH_EQ, pb.LinkTrain_M_SPEED_STEP:
		return spec, true, nil
	default:
		return ctoSpec{}, false, fmt.Errorf("completion_timeout %s is not supported with %s", cto, m)
	}
}

// validatePortCTO verifies PCIe CapVer >= 2 and valid DevCap2[3:0] range support.
func validatePortCTO(dev pci.Dev, capOffset int32, role string, spec ctoSpec) error {
	flags := pciReadWord(dev, capOffset+pci.ExpFlags)
	if isUnreachableWord(flags) {
		return fmt.Errorf("%s %s PCIe Capabilities register read 0x%04x", role, devBDF(dev), flags)
	}
	if ver := flags & pci.ExpFlagsVersMask; ver < pcieCapMinVerDevCtl2 {
		return fmt.Errorf("%s %s PCIe Capability version %d < %d; DevCtl2 unavailable", role, devBDF(dev), ver, pcieCapMinVerDevCtl2)
	}
	devCap2 := pciReadLong(dev, capOffset+pci.ExpDevCap2)
	if devCap2 == 0xffffffff {
		return fmt.Errorf("%s %s DevCap2 read 0x%08x", role, devBDF(dev), devCap2)
	}
	ranges := devCap2 & pci.ExpDevCap2CTOMask
	if ranges == 0 {
		return fmt.Errorf("%s %s does not support programmable Completion Timeout (DevCap2[3:0]=0x0)", role, devBDF(dev))
	}
	if validDevCap2CTOMask&(1<<ranges) == 0 {
		return fmt.Errorf("%s %s reports reserved DevCap2[3:0]=0x%x", role, devBDF(dev), ranges)
	}
	if ranges&spec.capBit == 0 {
		return fmt.Errorf("%s %s does not support requested Completion Timeout range bit 0x%x (DevCap2[3:0]=0x%x)", role, devBDF(dev), spec.capBit, ranges)
	}
	return nil
}

func validateLinksCTO(links []*Linktest, spec ctoSpec) error {
	for _, lt := range links {
		if err := validatePortCTO(lt.Dsp, lt.dspPCIeCapOffset, "DSP", spec); err != nil {
			return err
		}
		if err := validatePortCTO(lt.Usp, lt.uspPCIeCapOffset, "USP", spec); err != nil {
			return err
		}
	}
	return nil
}

// writeDevCtl2CTO RMWs DevCtl2[3:0] preserving [15:4] and verifies hardware readback.
func writeDevCtl2CTO(dev pci.Dev, capOffset int32, role string, wantCTO uint16) (uint16, error) {
	addr := capOffset + pci.ExpDevCtl2
	orig := pciReadWord(dev, addr)
	if isUnreachableWord(orig) {
		return 0, fmt.Errorf("%s %s DevCtl2 read 0x%04x", role, devBDF(dev), orig)
	}
	origCTO := orig & pci.ExpDevCtl2CTOMask
	want := wantCTO & pci.ExpDevCtl2CTOMask
	if origCTO == want {
		return origCTO, nil
	}
	pciWriteWord(dev, addr, (orig&^pci.ExpDevCtl2CTOMask)|want)
	got := pciReadWord(dev, addr)
	if isUnreachableWord(got) || got&pci.ExpDevCtl2CTOMask != want {
		if !isUnreachableWord(got) && got&pci.ExpDevCtl2CTOMask != origCTO {
			pciWriteWord(dev, addr, (got&^pci.ExpDevCtl2CTOMask)|origCTO)
		}
		return origCTO, fmt.Errorf("%s %s DevCtl2[3:0] readback 0x%x, want 0x%x (DevCtl2=0x%04x)", role, devBDF(dev), got&pci.ExpDevCtl2CTOMask, want, got)
	}
	return origCTO, nil
}

func (lt *Linktest) restorePortCTO(ctx context.Context, dev pci.Dev, capOffset int32, role string, origCTO uint16) {
	addr := capOffset + pci.ExpDevCtl2
	cur := pciReadWord(dev, addr)
	if isUnreachableWord(cur) {
		log.WarningContextf(ctx, "BDF:[%s]: Skipping %s DevCtl2[3:0] restore: read 0x%04x", lt.Cfg.GetUspBdf(), role, cur)
		return
	}
	origNibble := origCTO & pci.ExpDevCtl2CTOMask
	if want := (cur &^ pci.ExpDevCtl2CTOMask) | origNibble; cur != want {
		pciWriteWord(dev, addr, want)
		got := pciReadWord(dev, addr)
		if isUnreachableWord(got) || got&pci.ExpDevCtl2CTOMask != origNibble {
			log.WarningContextf(ctx, "BDF:[%s]: %s DevCtl2[3:0] restore readback 0x%x, want 0x%x (DevCtl2=0x%04x)",
				lt.Cfg.GetUspBdf(), role, got&pci.ExpDevCtl2CTOMask, origNibble, got)
			return
		}
	}
	log.V(1).InfoContextf(ctx, "BDF:[%s]: Restored %s DevCtl2[3:0]=0x%x", lt.Cfg.GetUspBdf(), role, origNibble)
}

func (lt *Linktest) restoreCTO(ctx context.Context, dspOrig, uspOrig uint16) {
	defer lt.restorePortCTO(ctx, lt.Dsp, lt.dspPCIeCapOffset, "DSP", dspOrig)
	if dspLnkSta, err := lt.waitDspL0(); err != nil {
		log.WarningContextf(ctx, "BDF:[%s]: Skipping USP DevCtl2[3:0] restore: link not ready (DSP LnkSta=0x%04x, err=%v)", lt.Cfg.GetUspBdf(), dspLnkSta, err)
		return
	}
	lt.restorePortCTO(ctx, lt.Usp, lt.uspPCIeCapOffset, "USP", uspOrig)
}

// applyCTO writes spec.regVal to DevCtl2[3:0] on DSP then USP and returns an idempotent
// restore callback. If USP write/verify fails, DSP is rolled back immediately.
func (lt *Linktest) applyCTO(ctx context.Context, spec ctoSpec) (func(), error) {
	dspOrig, err := writeDevCtl2CTO(lt.Dsp, lt.dspPCIeCapOffset, "DSP", spec.regVal)
	if err != nil {
		return func() {}, err
	}
	uspOrig, err := writeDevCtl2CTO(lt.Usp, lt.uspPCIeCapOffset, "USP", spec.regVal)
	if err != nil {
		lt.restorePortCTO(ctx, lt.Dsp, lt.dspPCIeCapOffset, "DSP", dspOrig)
		return func() {}, err
	}
	log.V(1).InfoContextf(ctx, "BDF:[%s]: Set DevCtl2[3:0]=0x%x (orig DSP=0x%x, USP=0x%x)", lt.Cfg.GetUspBdf(), spec.regVal, dspOrig, uspOrig)
	return sync.OnceFunc(func() { lt.restoreCTO(ctx, dspOrig, uspOrig) }), nil
}

// OverrideUSPBDFs replaces the USP BDF filter of cfg with bdfs, e.g. from a
// command line flag.
//
// Surrounding whitespace is trimmed from each entry and empty entries are
// dropped, so e.g. strings.Split("0000:16:00.0,", ",") selects one USP. It
// returns an error and leaves cfg unchanged if cfg is nil, if any entry is
// malformed, or if no entry is left, because an empty filter would select every
// link.
func OverrideUSPBDFs(cfg *pb.LinkTrain, bdfs []string) error {
	if cfg == nil {
		return errors.New("nil LinkTrain config")
	}
	var usp []string
	for _, bdf := range bdfs {
		bdf = strings.TrimSpace(bdf)
		if bdf == "" {
			continue
		}
		if _, _, _, _, err := pci.ParseBDF(bdf); err != nil {
			return fmt.Errorf("malformed USP BDF: %w", err)
		}
		usp = append(usp, bdf)
	}
	if len(usp) == 0 {
		return fmt.Errorf("no valid USP BDF given (input: %q)", bdfs)
	}
	if cfg.LinkTarget == nil {
		cfg.LinkTarget = &pb.PcieLinkTarget{}
	}
	cfg.LinkTarget.UspBdfs = usp
	return nil
}

// matchLinkTarget reports whether the link between the given USP and DSP
// matches the link target. The USP BDFs are not checked here, and the USP IDs
// are checked again only for completeness, because matchTestTarget checks both
// before looking up the DSP.
//
// A nil target, or an unset field within the target, is a wildcard.
func matchLinkTarget(uspInfo, dspInfo pci.PCIDevInfo, target *pb.PcieLinkTarget) bool {
	if target == nil {
		return true
	}
	return matchID(target.UspVendorId, uspInfo.VendorID) &&
		matchIDs(target.GetUspDeviceIds(), uspInfo.DeviceID) &&
		matchID(target.DspVendorId, dspInfo.VendorID) &&
		matchIDs(target.GetDspDeviceIds(), dspInfo.DeviceID) &&
		matchBDF(target.GetDspBdfs(), dspInfo)
}

// testTarget is a link selected for testing, with everything matchTestTarget
// already had to resolve in order to select it.
type testTarget struct {
	usp pci.Dev
	dsp pci.Dev
	// PCIe Capability offsets of the USP and the DSP.
	uspCapOffset int32
	dspCapOffset int32
}

// matchTestTarget checks if the device matches the test target specified in the
// LinkTrain proto. All the filters in the proto are ANDed.
//
// If any error occurs, returns (nil, error).
// If the device does not match the test target, returns (nil, nil).
// If the device matches the test target, returns the resolved link, nil.
var matchTestTarget = func(dev pci.Dev, cfg *pb.LinkTrain) (*testTarget, error) {
	d := dev.GetDevInfo()

	// Only tests the USPs that match the USP IDs and BDFs of link_target, if
	// it is specified. A non-matching device is skipped here, before its
	// config space is read and its DSP is looked up, so that an unrelated
	// device cannot fail the run. The DSP fields are checked after the DSP is
	// found below.
	if t := cfg.GetLinkTarget(); t != nil &&
		(!matchID(t.UspVendorId, d.VendorID) || !matchIDs(t.GetUspDeviceIds(), d.DeviceID) || !matchBDF(t.GetUspBdfs(), d)) {
		return nil, nil
	}

	// Only the first physical function of a device represents the link.
	if d.Dev != 0 || d.Func != 0 {
		return nil, nil
	}

	// Checks the PCIe port type. Only an endpoint or a switch upstream port
	// are eligible for training test.
	offset, terr := getPCIeCapOffset(dev)
	if terr != nil {
		// If there's any error getting the PCIe capability offset, the device
		// is to be excluded from testing.
		log.Warningf("BDF:[%s]: Failed to get PCIe Capability offset: %v", dev.BDFString(), terr)
		return nil, nil
	}
	portType := pciReadWord(dev, offset+pci.ExpFlags) & pci.ExpFlagsTypeMask
	portType = portType >> 4
	if portType != pci.ExpTypeEndpoint && portType != pci.ExpTypeUpstream {
		return nil, nil
	}

	// Dynamically filter out non-physical, internal Switch operational bridges.
	// Base Class 0x06 (Bridge) in byte 0x0B, Sub-Class 0x80 (Other Bridge) in byte 0x0A.
	if pciReadByte(dev, 0x0B) == 0x06 && pciReadByte(dev, 0x0A) == 0x80 {
		log.Infof("BDF:[%s]: [Notice] Dynamically skipping non-physical internal Switch bridge based on PCI Sub-Class (0x06:0x80).",
			dev.BDFString())
		return nil, nil
	}

	dsp, err := findDSP(dev)
	if err != nil {
		return nil, fmt.Errorf("failed to find the DSP of USP %s: %w", d.BDFStr(), err)
	}

	// Both ends of the link must match link_target, if it is specified. This
	// disambiguates links whose USPs share the same <vendor_id, device_id>.
	if !matchLinkTarget(d, dsp.GetDevInfo(), cfg.GetLinkTarget()) {
		log.Infof("BDF:[%s]: Skipping the link to DSP %s, which does not match link_target.",
			dev.BDFString(), devBDF(dsp))
		return nil, nil
	}

	dspOffset, terr := getPCIeCapOffset(dsp)
	if terr != nil {
		// As with the USP above, a DSP whose PCIe Capability cannot be read is
		// excluded from testing rather than failing the whole run, so that one
		// down link does not hide the results of every other link.
		log.Warningf("BDF:[%s]: Skipping the link to DSP %s: failed to get the DSP's PCIe Capability offset: %v",
			dev.BDFString(), devBDF(dsp), terr)
		return nil, nil
	}

	return &testTarget{usp: dev, dsp: dsp, uspCapOffset: offset, dspCapOffset: dspOffset}, nil
}

// getLinks gets a list of links according to the proto spec.
var getLinks = func(devs pci.Dev, cfg *pb.LinkTrain) ([]*Linktest, error) {
	linktests := make([]*Linktest, 0, numLinks)
	for dev := devs; dev.Valid(); dev = dev.GetNext() {
		tt, err := matchTestTarget(dev, cfg)
		if err != nil {
			return linktests, fmt.Errorf("failed to match the test target for device %s: %w", devBDF(dev), err)
		}
		if tt == nil {
			// The device is not a test target.
			continue
		}
		d := tt.usp.GetDevInfo()

		var lt Linktest
		lt.Usp = tt.usp
		lt.Dsp = tt.dsp
		lt.uspPCIeCapOffset = tt.uspCapOffset
		lt.dspPCIeCapOffset = tt.dspCapOffset
		lt.Cfg = proto.Clone(cfg).(*pb.LinkTrain)
		if err := extendLinkTrainFields(tt.usp, lt.Cfg, lt.uspPCIeCapOffset); err != nil {
			return linktests, fmt.Errorf("failed to extend the link train fields of USP %s (DSP %s): %w",
				d.BDFStr(), tt.dsp.BDFString(), err)
		}
		lt.chks = filterFields(lt.Cfg.GetField(), pb.LinkTrain_PciConfigField_S_CHECK)
		lt.logs = filterFields(lt.Cfg.GetField(), pb.LinkTrain_PciConfigField_S_LOG)
		lt.recs = filterFields(lt.Cfg.GetField(), pb.LinkTrain_PciConfigField_S_RECOVER)
		uspBdf := lt.Usp.BDFString()
		lt.Cfg.UspBdf = &uspBdf
		dspBdf := lt.Dsp.BDFString()
		lt.Cfg.DspBdf = &dspBdf
		passCnt := int32(0)
		lt.Cfg.PassCount = &passCnt
		failCnt := int32(0)
		lt.Cfg.FailCount = &failCnt
		if lt.Cfg.TrainingWaitMs == 0 {
			// Set to default value.
			lt.Cfg.TrainingWaitMs = uint32(defaultSbrWaitTrainTime.Milliseconds())
		}
		lt.sbrWaitTrainTime = time.Duration(lt.Cfg.TrainingWaitMs) * time.Millisecond
		lt.Pass = false

		// Wait time related.
		if lt.Cfg.ReenableWaitMsAfterDisable == 0 {
			lt.Cfg.ReenableWaitMsAfterDisable = uint32(defaultReenableWaitAfterDisable.Milliseconds())
		}
		lt.reenableWaitAfterDisable = time.Duration(lt.Cfg.GetReenableWaitMsAfterDisable()) * time.Millisecond
		lt.linkStatusPollInterval = defaultLinkStatusPollInterval
		lt.linkUpTimeout = defaultLinkUpTimeout
		lt.linkUpStableDelay = defaultLinkUpStableDelay
		lt.linkDownTimeout = defaultLinkDownTimeout
		lt.speedStepTimeout = speedStepTimeout(lt.Cfg)

		linktests = append(linktests, &lt)
	}
	return linktests, nil
}

// checkResult is the outcome of checking an USP's config registers against the proto spec.
type checkResult int

const (
	// checkPass means every checked field matched its expected value.
	checkPass checkResult = iota
	// checkFail means at least one checked field did not match its expected value.
	checkFail
	// checkNotL0 means the DSP remained stuck in Link Training, so no USP read was attempted.
	checkNotL0
	// checkUnreachable means the link is down or a config space read returned all ones, i.e. the
	// USP did not respond. The link is neither known good nor known bad.
	checkUnreachable
)

func (r checkResult) String() string {
	switch r {
	case checkPass:
		return "pass"
	case checkFail:
		return "fail"
	case checkNotL0:
		return "not_l0"
	case checkUnreachable:
		return "unreachable"
	default:
		return fmt.Sprintf("checkResult(%d)", int(r))
	}
}

// isUnreachableRead reports whether raw, a config space read of the given width, came back as all
// ones.
//
// When a device does not respond, the Root Complex synthesizes all ones for the read rather than
// surfacing an error, so the caller cannot distinguish "device gone" from "register happens to
// read all ones" except by content. Every field width this test reads has reserved bits that are
// hardwired to zero in a responding device, so an all-ones read means the device is not there.
// lnkdownUspLnkSta in trainpolling.go is the UINT16 case of the same value, and pollLinkUp and
// uspLinkSpeed already make this assumption.
func isUnreachableRead(size pb.LinkTrain_PciConfigField_SizeEnum, raw uint32) bool {
	switch size {
	case pb.LinkTrain_PciConfigField_UINT8:
		return raw == 0xff
	case pb.LinkTrain_PciConfigField_UINT16:
		return raw == uint32(lnkdownUspLnkSta)
	case pb.LinkTrain_PciConfigField_UINT32:
		return raw == 0xffffffff
	default:
		// Widths that check() does not read are never classified as unreachable, so that an
		// unhandled width falls through to the normal comparison rather than silently suppressing
		// a real mismatch.
		return false
	}
}

// isFieldReadUnreachable reports whether raw is all ones because dev stopped responding.
// Confirming Vendor ID (0x00) on the cold all-ones path avoids rejecting live registers that
// legitimately hold all ones (e.g., UINT8 Interrupt Line = 0xff or BAR/mask DWORDs).
func isFieldReadUnreachable(dev pci.Dev, size pb.LinkTrain_PciConfigField_SizeEnum, raw uint32) bool {
	return isUnreachableRead(size, raw) && isUnreachableWord(pciReadWord(dev, pci.RegVendorID))
}

// clearStaleFieldPass reverts S_PASS fields back to S_CHECK while preserving S_ERROR.
func (lt *Linktest) clearStaleFieldPass() {
	for _, f := range lt.chks {
		if f.GetState() == pb.LinkTrain_PciConfigField_S_PASS {
			f.State = pb.LinkTrain_PciConfigField_S_CHECK
		}
	}
}

// check checks config registers of an USP against the proto spec after waiting for DSP L0.
// On non-L0 or unreachable all-ones reads, it reverts stale S_PASS fields to S_CHECK (preserving S_ERROR)
// without emitting a measurement, returning checkUnreachable (link down/all-ones) or checkNotL0
// (stuck in Link Training). Initial checks (iteration < 0) keep passing fields in S_CHECK.
func (lt *Linktest) check(ctx context.Context, iteration int) checkResult {
	usp := lt.Usp
	chks := lt.chks
	if len(chks) == 0 {
		return checkPass
	}
	if dspLnkSta, err := lt.waitDspL0(); err != nil {
		lt.clearStaleFieldPass()
		log.ErrorContextf(ctx, "BDF:[%s]: [Iteration %4d] skipping USP field check: DSP LnkSta=0x%04x (%v)",
			lt.Cfg.GetUspBdf(), iteration, dspLnkSta, err)
		if isLinkDown(err) {
			return checkUnreachable
		}
		return checkNotL0
	}
	result := checkPass

	for i, f := range chks {
		v := readField(usp, f)
		hexWidth := (1 << f.GetSize()) * 2
		valStr := fmt.Sprintf("%*x", hexWidth, v)

		if isFieldReadUnreachable(usp, f.GetSize(), v) {
			lt.clearStaleFieldPass()
			log.ErrorContextf(ctx, "BDF:[%s]: [Iteration %4d][Field %-25s] config space read returned all ones "+
				"(0x%s); the USP is not responding, so the link state is unknown. Not scoring this as a "+
				"field mismatch.", lt.Cfg.GetUspBdf(), iteration, f.GetName(), valStr)
			return checkUnreachable
		}

		mSeries := &ocppb.MeasurementSeriesElement{
			Index:               lt.seriesCnt[i],
			MeasurementSeriesId: lt.seriesID[i],
			Value:               structpb.NewStringValue(valStr),
			Timestamp:           timestamppb.Now(),
		}
		stepArti := &ocppb.TestStepArtifact{
			Artifact:   &ocppb.TestStepArtifact_MeasurementSeriesElement{MeasurementSeriesElement: mSeries},
			TestStepId: lt.hwinfo,
		}
		outArti := &ocppb.OutputArtifact{
			Artifact: &ocppb.OutputArtifact_TestStepArtifact{TestStepArtifact: stepArti},
		}
		outputArtifact(outArti)
		lt.seriesCnt[i]++

		if f.Expected == nil {
			if f.GetState() != pb.LinkTrain_PciConfigField_S_ERROR {
				log.ErrorContextf(ctx, "BDF:[%s]: [Iteration %4d][Field %-25s] Field check missing expected value", lt.Cfg.GetUspBdf(), iteration, f.GetName())
			}
			f.State = pb.LinkTrain_PciConfigField_S_ERROR
			result = checkFail
		} else {
			fieldPass := (f.GetMask() & f.GetExpected()) == (f.GetMask() & v)
			if !fieldPass {
				result = checkFail
				log.ErrorContextf(ctx, "BDF:[%s]: [Iteration %4d][Field %-25s] Field check mismatch: actual 0x%0*x, expected 0x%0*x (state %s)",
					lt.Cfg.GetUspBdf(), iteration, f.GetName(), hexWidth, f.GetMask()&v, hexWidth, f.GetMask()&f.GetExpected(), f.GetState())
			}
			if f.GetState() == pb.LinkTrain_PciConfigField_S_CHECK || f.GetState() == pb.LinkTrain_PciConfigField_S_PASS {
				v = f.GetMask() & v
				f.Val = &v
				if fieldPass {
					if iteration >= 0 {
						f.State = pb.LinkTrain_PciConfigField_S_PASS
					}
				} else {
					f.State = pb.LinkTrain_PciConfigField_S_ERROR
				}
			}
		}
	}
	return result
}

// readField reads a single PciConfigField of the configured width from dev.
func readField(dev pci.Dev, f *pb.LinkTrain_PciConfigField) uint32 {
	switch f.GetSize() {
	case pb.LinkTrain_PciConfigField_UINT8:
		return uint32(pciReadByte(dev, int32(f.GetAddr())))
	case pb.LinkTrain_PciConfigField_UINT16:
		return uint32(pciReadWord(dev, int32(f.GetAddr())))
	case pb.LinkTrain_PciConfigField_UINT32:
		return uint32(pciReadLong(dev, int32(f.GetAddr())))
	default:
		return 0
	}
}

// log logs config register values of an USP according to the proto spec.
func (lt *Linktest) log() {
	if len(lt.logs) == 0 {
		return
	}
	if _, err := lt.waitDspL0(); err != nil {
		return
	}
	for _, f := range lt.logs {
		v := readField(lt.Usp, f)
		if isFieldReadUnreachable(lt.Usp, f.GetSize(), v) {
			return
		}
		v &= f.GetMask()
		f.Val = &v
		f.State = pb.LinkTrain_PciConfigField_S_LOGGED
	}
}

// record records config register values of an USP that will be restored later.
func (lt *Linktest) record() (err error) {
	if len(lt.recs) == 0 {
		return nil
	}
	defer func() {
		if err != nil {
			for _, r := range lt.recs {
				r.Val = nil
			}
		}
	}()
	if dspLnkSta, err := lt.waitDspL0(); err != nil {
		return fmt.Errorf("failed to record USP config registers (DSP LnkSta=0x%04x): %w", dspLnkSta, err)
	}
	for _, f := range lt.recs {
		v := readField(lt.Usp, f)
		if isFieldReadUnreachable(lt.Usp, f.GetSize(), v) {
			return &TrainError{Code: ErrLinkDown, Message: fmt.Sprintf("USP config register %s at 0x%x read all ones (0x%x)", f.GetName(), f.GetAddr(), v)}
		}
		v &= f.GetMask()
		f.Val = &v
	}
	return nil
}

// restore restores the recorded config register values.
func (lt *Linktest) restore(ctx context.Context) {
	if !slices.ContainsFunc(lt.recs, func(f *pb.LinkTrain_PciConfigField) bool { return f.Val != nil }) {
		return
	}
	if dspLnkSta, err := lt.waitDspL0(); err != nil {
		log.WarningContextf(ctx, "BDF:[%s]: Skipping USP config restore: DSP LnkSta=0x%04x (%v)",
			lt.Cfg.GetUspBdf(), dspLnkSta, err)
		return
	}
	usp := lt.Usp
	for _, f := range lt.recs {
		if f.Val == nil {
			continue
		}
		cur := readField(usp, f)
		if isFieldReadUnreachable(usp, f.GetSize(), cur) {
			log.WarningContextf(ctx, "BDF:[%s]: Stopping USP config restore at %s (0x%x): read all ones (0x%x)",
				lt.Cfg.GetUspBdf(), f.GetName(), f.GetAddr(), cur)
			return
		}
		v := (cur &^ f.GetMask()) | (f.GetVal() & f.GetMask())
		switch f.GetSize() {
		case pb.LinkTrain_PciConfigField_UINT8:
			pciWriteByte(usp, int32(f.GetAddr()), uint8(v))
		case pb.LinkTrain_PciConfigField_UINT16:
			pciWriteWord(usp, int32(f.GetAddr()), uint16(v))
		case pb.LinkTrain_PciConfigField_UINT32:
			pciWriteLong(usp, int32(f.GetAddr()), uint32(v))
		}
	}
}

// recordInitialCheckFail records a failed initial record(), check(-1), or initial link speed read. It logs S_LOG fields
// only on checkFail (skipping lt.log() on checkUnreachable and checkNotL0), clears stale S_PASS,
// marks the link failed, and emits diag. checkUnreachable leaves pass/fail counts untouched.
// res must not be checkPass.
func (lt *Linktest) recordInitialCheckFail(res checkResult, diag *ocppb.Diagnosis) {
	if res == checkFail {
		lt.log()
	}
	lt.clearStaleFieldPass()
	lt.Pass = false
	diag.Type = ocppb.Diagnosis_FAIL

	switch res {
	case checkUnreachable:
		log.Warningf("BDF:[%s]: device not responding during initial checking: %v", lt.Cfg.GetUspBdf(), lt)
		diag.Verdict = deviceUnresponsiveVerdict
		diag.Message = fmt.Sprintf("%s device did not respond to config space access "+
			"during LTT initial checking: the read returned all ones. The link state is unknown "+
			"and no field check was performed", lt.hwinfo)
	default:
		failCnt := lt.Cfg.GetFailCount() + 1
		lt.Cfg.FailCount = &failCnt
		log.Warningf("BDF:[%s]: Initial checking failed: %v", lt.Cfg.GetUspBdf(), lt)
		diag.Verdict = "ltt-initial-checking-failed"
		diag.Message = fmt.Sprintf("%s link failed LTT initial checking: pass_count=%d; fail_count=%d",
			lt.hwinfo, lt.Cfg.GetPassCount(), lt.Cfg.GetFailCount())
	}

	outputArtifact(&ocppb.OutputArtifact{
		Artifact: &ocppb.OutputArtifact_TestStepArtifact{
			TestStepArtifact: &ocppb.TestStepArtifact{
				Artifact:   &ocppb.TestStepArtifact_Diagnosis{Diagnosis: diag},
				TestStepId: lt.hwinfo,
			},
		},
	})
}

// trainLoop trains one link iteratively.
var trainLoop = func(ctx context.Context, lt *Linktest) {
	cfg := lt.Cfg
	itr := int(cfg.GetIterations())
	lt.Pass = false
	lt.initialSpeed = 0

	// OCP TestStepStart
	lt.hwinfo = lt.Usp.BDFString()
	stepStart := &ocppb.TestStepStart{
		Name: strings.TrimPrefix(cfg.GetMethod().String(), "M_") + "@" + lt.hwinfo,
	}
	stepArti := &ocppb.TestStepArtifact{
		Artifact:   &ocppb.TestStepArtifact_TestStepStart{TestStepStart: stepStart},
		TestStepId: lt.hwinfo,
	}
	outArti := &ocppb.OutputArtifact{
		Artifact: &ocppb.OutputArtifact_TestStepArtifact{TestStepArtifact: stepArti},
	}
	outputArtifact(outArti)

	// Starts one MeasurementSeries per checker.
	for i, f := range lt.chks {
		lt.seriesCnt = append(lt.seriesCnt, 0)

		if f.Expected == nil {
			if f.GetState() != pb.LinkTrain_PciConfigField_S_ERROR {
				log.ErrorContextf(ctx, "BDF:[%s]: [Field %-25s] Field check missing expected value", lt.Cfg.GetUspBdf(), f.GetName())
			}
			state := pb.LinkTrain_PciConfigField_S_ERROR
			f.State = state
			lt.seriesID = append(lt.seriesID, "")
			continue
		}

		var seriesFmt string
		var valFmt string
		switch f.GetSize() {
		case pb.LinkTrain_PciConfigField_UINT8:
			seriesFmt = "%s:%04X.%s==%02x:%02x"
			valFmt = "%02x"
		case pb.LinkTrain_PciConfigField_UINT16:
			seriesFmt = "%s:%04X.%s==%04x:%04x"
			valFmt = "%04x"
		case pb.LinkTrain_PciConfigField_UINT32:
			seriesFmt = "%s:%04X.%s==%08x:%08x"
			valFmt = "%08x"
		}
		lt.seriesID = append(lt.seriesID,
			fmt.Sprintf(seriesFmt, f.GetName(), f.GetAddr(), f.GetSize().String(), f.GetExpected(), f.GetMask()))
		val := &ocppb.Validator{
			Name:  lt.seriesID[i],
			Type:  ocppb.Validator_EQUAL,
			Value: structpb.NewStringValue(fmt.Sprintf(valFmt, (f.GetMask() & f.GetExpected()))),
		}
		mSeries := &ocppb.MeasurementSeriesStart{
			Name:                strings.ToLower(fmt.Sprintf("%s-%04x-"+valFmt, f.GetName(), f.GetAddr(), f.GetExpected())),
			MeasurementSeriesId: lt.seriesID[i],
			HardwareInfoId:      lt.hwinfo,
			Validators:          []*ocppb.Validator{val},
		}
		stepArti = &ocppb.TestStepArtifact{
			Artifact:   &ocppb.TestStepArtifact_MeasurementSeriesStart{MeasurementSeriesStart: mSeries},
			TestStepId: lt.hwinfo,
		}
		outArti = &ocppb.OutputArtifact{
			Artifact: &ocppb.OutputArtifact_TestStepArtifact{TestStepArtifact: stepArti},
		}
		outputArtifact(outArti)
	}
	canceled := false
	defer func() {
		for i, id := range lt.seriesID {
			if id != "" {
				outputArtifact(&ocppb.OutputArtifact{Artifact: &ocppb.OutputArtifact_TestStepArtifact{TestStepArtifact: &ocppb.TestStepArtifact{
					Artifact: &ocppb.TestStepArtifact_MeasurementSeriesEnd{MeasurementSeriesEnd: &ocppb.MeasurementSeriesEnd{MeasurementSeriesId: id, TotalCount: lt.seriesCnt[i]}}, TestStepId: lt.hwinfo,
				}}})
			}
		}
		st := ocppb.TestRunEnd_COMPLETE
		if canceled {
			st = ocppb.TestRunEnd_ERROR
		}
		outputArtifact(&ocppb.OutputArtifact{Artifact: &ocppb.OutputArtifact_TestStepArtifact{TestStepArtifact: &ocppb.TestStepArtifact{
			Artifact: &ocppb.TestStepArtifact_TestStepEnd{TestStepEnd: &ocppb.TestStepEnd{Status: st}}, TestStepId: lt.hwinfo,
		}}})
	}()

	diag := &ocppb.Diagnosis{
		Type:           ocppb.Diagnosis_UNKNOWN,
		HardwareInfoId: lt.hwinfo,
	}

	if ctx.Err() == nil {
		if err := lt.record(); err != nil {
			res := checkNotL0
			if isLinkDown(err) {
				res = checkUnreachable
			}
			log.ErrorContextf(ctx, "BDF:[%s]: Initial register record failed: %v", cfg.GetUspBdf(), err)
			lt.recordInitialCheckFail(res, diag)
			return
		}
		if res := lt.check(ctx, -1); res != checkPass {
			lt.recordInitialCheckFail(res, diag)
			return
		}
		dspLnkSta, err := lt.waitDspL0()
		if err != nil {
			res := checkNotL0
			if isLinkDown(err) {
				res = checkUnreachable
			}
			log.ErrorContextf(ctx, "BDF:[%s]: Initial link speed read failed: %v", cfg.GetUspBdf(), err)
			lt.recordInitialCheckFail(res, diag)
			return
		}
		lt.initialSpeed = dspLnkSta & pci.ExpLnkStaSpeedMask
	}

	// Apply optional Completion Timeout override strictly after lt.record() and
	// restore it explicitly right after the loop (with defer as panic backstop)
	// before lt.restore().
	restoreCTO := func() {}
	var ctoErr error
	if cto, hasCTO, err := validateCompletionTimeout(cfg); err != nil {
		ctoErr = err
	} else if hasCTO && itr > 0 && ctx.Err() == nil {
		restoreCTO, ctoErr = lt.applyCTO(ctx, cto)
	}
	defer restoreCTO()

	// Set on the iteration that finds the device off the bus, which is always the last iteration
	// to run since the loop breaks as soon as it is set. It decides the verdict: a run whose only
	// failure was an unresponsive device has not demonstrated a link defect, so it must not be
	// reported as one.
	deviceUnresponsive := false

	for i := 0; i < itr && ctoErr == nil; i++ {
		if ctx.Err() != nil {
			log.WarningContextf(ctx, "BDF:[%s]: Link training cancelled before iteration %d of %d: %v", cfg.GetUspBdf(), i, itr, ctx.Err())
			break
		}
		timeBeforeIteration := time.Now()
		var trainErr error
		switch lt.Cfg.GetMethod() {
		case pb.LinkTrain_M_RETRAIN_DEFAULT:
			trainErr = lt.retrain()
		case pb.LinkTrain_M_RETRAIN_WITH_EQ:
			trainErr = lt.retrainWithEQ()
		case pb.LinkTrain_M_SBR:
			trainErr = lt.secondaryBusReset()
		case pb.LinkTrain_M_REENABLE:
			trainErr = lt.reenable()
		case pb.LinkTrain_M_SPEED_STEP:
			trainErr = lt.speedStep()
		}
		iterationDuration := time.Now().Sub(timeBeforeIteration)
		if trainErr != nil {
			log.ErrorContextf(ctx, "BDF:[%s]: Link training failed (time spent: %v): %v",
				lt.Cfg.GetUspBdf(), iterationDuration, trainErr)
		}
		// A device that is not answering reaches us two ways: as ErrLinkDown from the training
		// method, which is the usual path now that pollLinkUp classifies a persistently all-ones
		// Link Status, or from check() below on the paths where no training error was raised.
		checkPassed := true
		deviceUnresponsive = isLinkDown(trainErr)
		skipLog := deviceUnresponsive
		if trainErr == nil || needFieldCheck(trainErr) {
			switch lt.check(ctx, i) {
			case checkFail:
				checkPassed = false
			case checkNotL0:
				checkPassed, skipLog = false, true
			case checkUnreachable:
				deviceUnresponsive, skipLog = true, true
			}
		}
		if trainErr != nil || !checkPassed || deviceUnresponsive {
			// Always logs the first failure.
			if cfg.GetFailCount() == 0 && !skipLog {
				lt.log()
			}
			failCnt := cfg.GetFailCount() + 1
			cfg.FailCount = &failCnt
			// By default, continues testing after the first failure, unless
			// continue is set to false.
			if cfg.Continue != nil && !cfg.GetContinue() {
				break
			}
			// Once config space reads come back all ones the device is off the bus, and nothing
			// this side of the link can bring it back: there is no path for the CPU to reach a
			// device that is not decoding config transactions. Every remaining iteration would
			// spend the full linkUpTimeout and report the same thing, so stop regardless of
			// continue.
			if deviceUnresponsive {
				log.WarningContextf(ctx, "BDF:[%s]: device stopped responding to config space access; "+
					"stopping after iteration %d of %d. The link cannot be measured or recovered "+
					"from here.", lt.Cfg.GetUspBdf(), i, itr)
				break
			}
		} else {
			passCnt := cfg.GetPassCount() + 1
			cfg.PassCount = &passCnt
		}
		log.V(1).InfoContextf(ctx, "BDF:[%s]: Iteration:%d; Pass:%d; Fail:%d; TrainingTimeSpent: %v; TrainErr: %v",
			cfg.GetUspBdf(), i, cfg.GetPassCount(), cfg.GetFailCount(), iterationDuration, trainErr)
	}

	restoreCTO()

	// Snapshot cancellation once so Diagnosis and TestStepEnd cannot contradict each other.
	canceled = ctx.Err() != nil
	emitDiag := true
	// Logs at the end if no failure.
	if ctoErr != nil {
		log.ErrorContextf(ctx, "BDF:[%s]: Completion Timeout override failed: %v", cfg.GetUspBdf(), ctoErr)
		cfg.FailCount = proto.Int32(cfg.GetFailCount() + 1)
		diag.Type = ocppb.Diagnosis_FAIL
		diag.Verdict = "ltt-failed"
		diag.Message = fmt.Sprintf("%s failed to configure Completion Timeout: %v", lt.hwinfo, ctoErr)
	} else if canceled && cfg.GetFailCount() == 0 {
		emitDiag = false // Avoid emitting an unmapped verdict on cancel.
	} else if cfg.GetFailCount() == 0 && cfg.GetPassCount() > 0 {
		lt.log()
		lt.Pass = true
		diag.Type = ocppb.Diagnosis_PASS
		diag.Verdict = "ltt-passed"
		diag.Message = fmt.Sprintf("%s link passed LTT: pass_count=%d; fail_count=%d",
			lt.hwinfo, cfg.GetPassCount(), cfg.GetFailCount())
	} else if deviceUnresponsive && cfg.GetFailCount() == 1 {
		// The loop breaks on the unresponsive iteration, so that iteration is always the last and
		// fail_count == 1 means it was the only failure of the run: nothing was ever observed
		// about link speed or width, and reporting ltt-failed would claim a defect that was never
		// seen. A run that saw a real mismatch first and then lost the device keeps ltt-failed.
		diag.Type = ocppb.Diagnosis_FAIL
		diag.Verdict = deviceUnresponsiveVerdict
		diag.Message = fmt.Sprintf("%s device stopped responding to config space access "+
			"during LTT: every read returned all ones. The link state is unknown: "+
			"pass_count=%d; fail_count=%d",
			lt.hwinfo, cfg.GetPassCount(), cfg.GetFailCount())
	} else {
		diag.Type = ocppb.Diagnosis_FAIL
		diag.Verdict = "ltt-failed"
		diag.Message = fmt.Sprintf("%s link failed LTT: pass_count=%d; fail_count=%d",
			lt.hwinfo, cfg.GetPassCount(), cfg.GetFailCount())
	}

	if !lt.Pass {
		lt.clearStaleFieldPass()
	}
	if emitDiag {
		stepArti = &ocppb.TestStepArtifact{
			Artifact:   &ocppb.TestStepArtifact_Diagnosis{Diagnosis: diag},
			TestStepId: lt.hwinfo,
		}
		outArti = &ocppb.OutputArtifact{
			Artifact: &ocppb.OutputArtifact_TestStepArtifact{TestStepArtifact: stepArti},
		}
		outputArtifact(outArti)
	}

	// Restores the recorded fields.
	lt.restore(ctx)
}

// ocpTestRunStart starts an OCP TestRun
var ocpTestRunStart = func(cfg *pb.LinkTrain) {
	if testRunStart == nil {
		if f, err := os.OpenFile("/dev/null", os.O_RDWR|os.O_CREATE|os.O_APPEND, 0777); err != nil {
			log.Fatalf("error opening /dev/null : %v", err)
		} else {
			OcpInit(f, fmt.Sprintf("pcie_ltt_%s", strings.TrimPrefix(cfg.GetMethod().String(), "M_")), "undefined", fmt.Sprint(os.Args))
		}
	}

	ver := &ocppb.SchemaVersion{
		Major: 2,
		Minor: 0,
	}
	artiOut := &ocppb.OutputArtifact{
		Artifact: &ocppb.OutputArtifact_SchemaVersion{SchemaVersion: ver},
	}
	outputArtifact(artiOut)

	dutInfo := &ocppb.DutInfo{
		DutInfoId:     "this_pcie",
		Name:          "pcie_lmt_dut_info",
		SoftwareInfos: []*ocppb.SoftwareInfo{},
	}

	var hwInfo *ocppb.HardwareInfo
	for _, lt := range Lts {
		hwInfo = &ocppb.HardwareInfo{
			HardwareInfoId: lt.Dsp.BDFString(),
			Name:           "DSP",
		}
		dutInfo.HardwareInfos = append(dutInfo.HardwareInfos, hwInfo)

		hwInfo = &ocppb.HardwareInfo{
			HardwareInfoId: lt.Usp.BDFString(),
			Name:           "USP",
		}
		dutInfo.HardwareInfos = append(dutInfo.HardwareInfos, hwInfo)
	}

	testRunStart.DutInfo = dutInfo
	runArti := &ocppb.TestRunArtifact{
		Artifact: &ocppb.TestRunArtifact_TestRunStart{TestRunStart: testRunStart},
	}
	artiOut = &ocppb.OutputArtifact{
		Artifact: &ocppb.OutputArtifact_TestRunArtifact{TestRunArtifact: runArti},
	}
	outputArtifact(artiOut)

	testRunEnd = &ocppb.TestRunEnd{
		Status: ocppb.TestRunEnd_UNKNOWN,
		Result: ocppb.TestRunEnd_NOT_APPLICABLE,
	}
}

// LinkTrain is the top-level function.
// It identifies links to be tested, tests them in parallel, and writes out the result.
func LinkTrain(cfg *pb.LinkTrain) (bool, error) {
	return RunContext(context.Background(), cfg)
}

// RunContext is like LinkTrain, but stops cleanly between training
// iterations when ctx is canceled so deferred register restoration runs.
func RunContext(ctx context.Context, cfg *pb.LinkTrain) (pass bool, _ error) {
	if err := validateLinkTarget(cfg.GetLinkTarget()); err != nil {
		return false, err
	}
	if err := validateSpeedSteps(cfg); err != nil {
		return false, err
	}
	cto, hasCTO, err := validateCompletionTimeout(cfg)
	if err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	pci.Init()
	defer pci.Cleanup()

	// Gets a list of PCI devices.
	devs := pciScanDevices()
	if !pciDevValid(devs) {
		err = fmt.Errorf("no pcie devices found")
		return false, err
	}

	if Lts, err = getLinks(devs, cfg); err != nil {
		return false, err
	}

	if len(Lts) == 0 {
		err = fmt.Errorf("no downstream device matches the proto spec")
		return false, err
	}

	if hasCTO {
		if err := validateLinksCTO(Lts, cto); err != nil {
			return false, err
		}
	}
	if cfg.GetMethod() == pb.LinkTrain_M_SPEED_STEP {
		if err := validateLinksCXLSpeedSteps(Lts, cfg.GetSpeedStep().GetSpeeds()); err != nil {
			return false, err
		}
	}

	// Starts OCP TestRun
	ocpTestRunStart(cfg)

	// Trains all links in parallel. Waits for all links to finish testing.
	var wg sync.WaitGroup
	for _, lt := range Lts {
		// If runs in series, waits for the previous iteration to finish.
		if lt.Cfg.Parallel == nil || !lt.Cfg.GetParallel() {
			wg.Wait()
		}
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			trainLoop(ctx, lt)
		})
	}
	wg.Wait()

	// Snapshot cancellation once so TestRunEnd and the return value cannot contradict each other.
	ctxErr := ctx.Err()

	// OCP TestRunEnd
	if ctxErr != nil {
		testRunEnd.Status = ocppb.TestRunEnd_ERROR // Result remains NOT_APPLICABLE from ocpTestRunStart.
	} else {
		testRunEnd.Status = ocppb.TestRunEnd_COMPLETE
		testRunEnd.Result = ocppb.TestRunEnd_PASS
		for _, lt := range Lts {
			if !lt.Pass {
				testRunEnd.Result = ocppb.TestRunEnd_FAIL
			}
		}
	}
	runArti := &ocppb.TestRunArtifact{
		Artifact: &ocppb.TestRunArtifact_TestRunEnd{TestRunEnd: testRunEnd},
	}
	artiOut := &ocppb.OutputArtifact{
		Artifact: &ocppb.OutputArtifact_TestRunArtifact{TestRunArtifact: runArti},
	}
	outputArtifact(artiOut)
	ocpPipeLock.Lock()
	ocpPipe.Close()
	ocpPipeLock.Unlock()

	if ctxErr != nil {
		return false, ctxErr
	}

	for _, lt := range Lts {
		if !lt.Pass {
			return false, nil
		}
	}
	return true, nil
}

// WriteResultPbtxt writes out the result in a pb.txt.
func WriteResultPbtxt(outfn string) error {
	// Marshals test results into pbtxt bytes per link.
	cfgs := make([]*pb.LinkTrain, len(Lts))
	for i, lt := range Lts {
		cfgs[i] = lt.Cfg
	}
	ltt := new(pb.LinkTrainTests)
	ltt.LinkTrain = cfgs

	opt := &prototext.MarshalOptions{Multiline: true, Indent: "  "}
	data, err := opt.Marshal(ltt)
	if err != nil {
		return err
	}
	if err := os.WriteFile(outfn, data, 0600); err != nil {
		return err
	}
	return nil
}

// RunWithSignalUnwind runs fn with a context canceled on SIGINT or SIGTERM.
// On the first signal, signal notification stops immediately so a second signal
// terminates the process right away via default disposition. When fn unwinds
// and returns context.Canceled due to a caught signal, RunWithSignalUnwind logs
// the error, calls flush if non-nil, resets the signal to SIG_DFL, and re-raises
// it so callers observe WIFSIGNALED termination instead of a normal exit code.
func RunWithSignalUnwind(flush func(), fn func(context.Context) error) error {
	sigCh := make(chan os.Signal, 1)
	signalNotify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	ctx, cancel := context.WithCancel(context.Background())
	var caughtSig atomic.Int32
	var sigWG sync.WaitGroup
	sigWG.Go(func() {
		select {
		case s := <-sigCh:
			signalStop(sigCh)
			if sig, ok := s.(syscall.Signal); ok {
				caughtSig.Store(int32(sig))
			}
			cancel()
		case <-ctx.Done():
		}
	})
	err := func() error {
		defer func() {
			signalStop(sigCh)
			cancel()
			sigWG.Wait()
		}()
		return fn(ctx)
	}()
	if sig := syscall.Signal(caughtSig.Load()); sig != 0 && errors.Is(err, context.Canceled) {
		log.ErrorContext(ctx, err)
		if flush != nil {
			flush()
		}
		signalReset(sig)
		if signalKill(os.Getpid(), sig) == nil {
			time.Sleep(time.Second) // Let default signal disposition terminate the process.
		}
	}
	return err
}
