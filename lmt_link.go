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

// Link-level procedures, including parallel lane margining and synchronizaiton.

/*
// The Cgo import here is only for using pciutils constants.
#include "lib/header.h"
*/
import (
	"C"
)

import (
	"fmt"
	"slices"
	"strings"
	"sync"

	log "github.com/golang/glog"
	structpb "google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/proto"
	ocppb "ocpdiag/results_go_proto"
	lmtpb "lmt_go.proto"
	pci "pciutils"
)

// /////////////////////////////////////////////////////////////////////////////////////////////////
// Disclaimer: The terms here are not strictly following the PCIe terminology for legacy and
//             implementation reasons.

// marginLink conducts USP and DSP lane margining in parallel according to the TestSpecs.
func (lt *linktest) marginLink() {
	lt.prepLink()
	defer lt.restoreLink()
	// Creates and initializes lanes under each receiver port, only when it's specified and
	// ready to be tested.
	// Collects only those lanes to be tested in an array slice.
	cfg := lt.pb
	// Reads if retimer presents
	addr := lt.dsp.pcieCapOffset + C.PCI_EXP_LNKSTA2
	val := readWord(lt.dsp.dev, addr)
	// Receiver ports and lanes initialization
	for i := range lt.allRx {
		lt.allRx[i] = createReceiver(lt, lmtpb.LinkMargin_ReceiverEnum(i), val)
	}

	// Enlists the test specs from config.
	for _, spec := range cfg.GetTestSpecs() {
		if spec.GetReceiver() == lmtpb.LinkMargin_R_BROADCAST0 ||
			spec.GetReceiver() == lmtpb.LinkMargin_R_RESERVED {
			log.Warningf("%s: Illegal test_specs receiver: %s. The test_spec is ignored.",
				linkRepr(lt.usp.dev, spec.GetReceiver()), spec.GetReceiver().String())
			continue
		}

		rxpt := lt.allRx[spec.GetReceiver()]
		if rxpt == nil {
			log.Warningf("%s: The test_specs receiver: %s is not present on the link. The test_spec is ignored.",
				linkRepr(lt.usp.dev, spec.GetReceiver()), spec.GetReceiver().String())
			continue
		}

		rxpt.testReady = true
		if spec.GetAspect() != lmtpb.LinkMargin_M_VOLTAGE &&
			spec.GetAspect() != lmtpb.LinkMargin_M_TIMING {
			log.Warningf("%s: The test_spec is missing the aspect (T or V). The test_spec is ignored.",
				linkRepr(lt.usp.dev, spec.GetReceiver()))
			rxpt.testReady = false
			continue
		}
		for n, lane := range rxpt.lanes {
			if len(spec.GetLaneNumber()) != 0 && !slices.Contains(spec.GetLaneNumber(), uint32(n)) {
				continue
			}
			if spec.GetAspect() == lmtpb.LinkMargin_M_VOLTAGE {
				lane.Vspec = proto.Clone(spec).(*lmtpb.LinkMargin_TestSpec)
			} else {
				lane.Tspec = proto.Clone(spec).(*lmtpb.LinkMargin_TestSpec)
			}
		}
	}

	const numLanes = 16 // estimated array-initial-size of lanes per port.
	lanes := make([]*lmtpb.LinkMargin_Lane, 0, maxRxPerLink*numLanes)
	// Tests upstream lanes in parallel, followed by downstream lanes in parallel,
	// with wait in between to avoid pcilib sysfs error
	linkcheck := true
	for _, r := range lt.allRx {
		if r == nil {
			continue
		} // Skips R_BROADCAST0 = 0 and R_RESERVED = 7
		if !r.testReady {
			continue
		} // Skips receivers not tested
		if !linkcheck {
			continue
		} // skip the rest of RX if link is no good.
		log.V(1).Infof("%s: Margining lanes at receiver", r.rxRepr())

		// OCP TestStepStart
		stepStart := &ocppb.TestStepStart{
			Name: "LMT@" + r.hwinfo,
		}
		stepArti := &ocppb.TestStepArtifact{
			Artifact:   &ocppb.TestStepArtifact_TestStepStart{stepStart},
			TestStepId: r.hwinfo,
		}
		outArti := &ocppb.OutputArtifact{
			Artifact: &ocppb.OutputArtifact_TestStepArtifact{stepArti},
		}
		outputArtifact(outArti)

		r.marginLanes()

		// Checks if the link is still at the same width and speed.
		addr := r.port.pcieCapOffset + C.PCI_EXP_LNKSTA
		val := pci.ReadWord(r.port.dev, addr)
		width := uint32((val & C.PCI_EXP_LNKSTA_WIDTH) >> LinkStatusWidthPos)
		gen := uint32(val & C.PCI_EXP_LNKSTA_SPEED)

		if width != r.port.width || gen != r.port.gen {
			linkcheck = false
			message := fmt.Sprintf("Link width/speed changed from gen%dx%d to gen%dx%d.",
				r.port.gen, r.port.width, gen, width)
			log.Errorf("%s: Post margin, %s", r.rxRepr(), message)

			fullMessage := lt.pb.GetMessage() + message + " | "
			lt.pb.Message = &fullMessage
		}

		validator := &ocppb.Validator{
			Name:  "Link Width Check",
			Type:  ocppb.Validator_EQUAL,
			Value: structpb.NewNumberValue(float64(r.port.width)),
		}
		m := &ocppb.Measurement{
			Name:           fmt.Sprintf("width-%s", r.port.dev.BDFString()),
			Value:          structpb.NewNumberValue(float64(width)),
			HardwareInfoId: r.hwinfo,
			Validators:     []*ocppb.Validator{validator},
		}
		stepArti = &ocppb.TestStepArtifact{
			Artifact:   &ocppb.TestStepArtifact_Measurement{Measurement: m},
			TestStepId: r.hwinfo,
		}
		outArti = &ocppb.OutputArtifact{
			Artifact: &ocppb.OutputArtifact_TestStepArtifact{stepArti},
		}
		outputArtifact(outArti)

		validator = &ocppb.Validator{
			Name:  "Link Speed Check",
			Type:  ocppb.Validator_EQUAL,
			Value: structpb.NewNumberValue(float64(r.port.gen)),
		}
		m = &ocppb.Measurement{
			Name:           fmt.Sprintf("speed-%s", r.port.dev.BDFString()),
			Value:          structpb.NewNumberValue(float64(gen)),
			HardwareInfoId: r.hwinfo,
			Validators:     []*ocppb.Validator{validator},
		}
		stepArti = &ocppb.TestStepArtifact{
			Artifact:   &ocppb.TestStepArtifact_Measurement{Measurement: m},
			TestStepId: r.hwinfo,
		}
		outArti = &ocppb.OutputArtifact{
			Artifact: &ocppb.OutputArtifact_TestStepArtifact{stepArti},
		}
		outputArtifact(outArti)

		lanes = append(lanes, r.diagnoseLanes(linkcheck, gen, width)...)

		// OCP TestStepEnd
		stepEnd := &ocppb.TestStepEnd{
			Status: ocppb.TestRunEnd_COMPLETE,
		}
		stepArti = &ocppb.TestStepArtifact{
			Artifact:   &ocppb.TestStepArtifact_TestStepEnd{stepEnd},
			TestStepId: r.hwinfo,
		}
		outArti = &ocppb.OutputArtifact{
			Artifact: &ocppb.OutputArtifact_TestStepArtifact{stepArti},
		}
		outputArtifact(outArti)
	}

	lt.pb.ReceiverLanes = lanes
}

// createReceiver creates the receiver rxEnum of the link lt, and initializes its lanes.
// dspLnkSta2 is the DSP Link Status 2 register, which tells which retimers are present.
// It returns nil for the broadcast and reserved receiver numbers, and for the receivers
// of an absent retimer.
func createReceiver(lt *linktest, rxEnum lmtpb.LinkMargin_ReceiverEnum, dspLnkSta2 uint16) *receiver {
	retimer0 := (dspLnkSta2 & C.PCI_EXP_LINKSTA2_RETIMER) != 0
	retimer1 := (dspLnkSta2 & C.PCI_EXP_LINKSTA2_2RETIMERS) != 0
	// The index corresponds to the receiver number, where 0 is for broadcasting. not an actual
	// receiver point. Only 1 to 6 are valid
	if rxEnum == lmtpb.LinkMargin_R_BROADCAST0 ||
		rxEnum == lmtpb.LinkMargin_R_RESERVED {
		return nil
	}
	// Skips retimer receivers if they are not detected
	if (rxEnum == lmtpb.LinkMargin_R_RTU_B2 ||
		rxEnum == lmtpb.LinkMargin_R_RTD_C3) && !retimer0 {
		return nil
	}
	if (rxEnum == lmtpb.LinkMargin_R_RTU_D4 ||
		rxEnum == lmtpb.LinkMargin_R_RTD_E5) && !retimer1 {
		return nil
	}

	rxpt := new(receiver)
	rxpt.testReady = false
	rxpt.rec = rxEnum
	// Other than the USP, all retimer and usp receivers run from the DSP port.
	if rxpt.rec == lmtpb.LinkMargin_R_USP_F6 {
		rxpt.port = lt.usp
	} else {
		rxpt.port = lt.dsp
	}
	rxpt.hwinfo = "BDF=" + rxpt.port.dev.BDFString() + ";RX=" + strings.TrimPrefix(rxpt.rec.String(), "R_")
	rxpt.linkwg = lt.wg
	rxpt.rxwg = new(sync.WaitGroup)
	rxpt.lanes = make([]*Lane, rxpt.port.width, rxpt.port.width)
	for i := range rxpt.lanes {
		rxpt.lanes[i] = new(Lane)
		rxpt.lanes[i].Init(lt.pb, rxpt.port.dev, i, rxpt.port.lmrAddr,
			rxpt.rec, rxpt.port.speed, rxpt.rxwg, rxpt.linkwg, rxpt)
	}
	// Run lanes in parallel if the receiver lane has independent error sampler.
	var err error
	if rxpt.parallel, err = rxpt.lanes[0].GetIndErrorSampler(); err != nil {
		message := lt.pb.GetMessage() + err.Error() + " | "
		lt.pb.Message = &message
	}
	// Registers the margin hooks.
	rxpt.marginHooks = buildMarginHooks(rxpt)
	return rxpt
}

// diagnoseLanes gathers the results of the lanes that completed margining and outputs the
// receiver's OCP Diagnosis artifact. Lanes that failed early with an execution error already
// streamed an OCP error artifact, so they are left out of the tested and failed counts, and no
// Diagnosis is output when every tested lane failed early. A link width/speed change (linkcheck
// false) always outputs a FAIL Diagnosis.
func (r *receiver) diagnoseLanes(linkcheck bool, gen, width uint32) []*lmtpb.LinkMargin_Lane {
	var lanes []*lmtpb.LinkMargin_Lane
	lncnt, failcnt, errcnt := 0, 0, 0
	for _, ln := range r.lanes {
		if ln.Vspec == nil && ln.Tspec == nil {
			continue
		}
		lanepb := ln.GatherResult()
		if lanepb == nil {
			errcnt++
			continue
		}
		lanes = append(lanes, lanepb)
		lncnt++
		if !ln.Pass {
			failcnt++
		}
	}

	if linkcheck && lncnt == 0 && errcnt > 0 {
		log.Warningf("%s: Skipping diagnosis because all %d tested lane(s) failed early with execution errors.",
			r.rxRepr(), errcnt)
		return lanes
	}

	diag := &ocppb.Diagnosis{
		Type:           ocppb.Diagnosis_UNKNOWN,
		HardwareInfoId: r.hwinfo,
	}
	if !linkcheck {
		diag.Type = ocppb.Diagnosis_FAIL
		diag.Verdict = "pcie_lmt-rx_ln-fail"
		diag.Message = fmt.Sprintf("Link width/speed changed from gen%dx%d to gen%dx%d.",
			r.port.gen, r.port.width, gen, width)
	} else if lncnt == 0 {
		diag.Verdict = "pcie_lmt-rx_ln-unknown"
		diag.Message = "0 Rx-lane tested."
	} else if failcnt == 0 {
		diag.Type = ocppb.Diagnosis_PASS
		diag.Verdict = "pcie_lmt-rx_ln-pass"
		diag.Message = fmt.Sprintf("%d Rx-lane tested. All passed.", lncnt)
	} else {
		diag.Type = ocppb.Diagnosis_FAIL
		diag.Verdict = "pcie_lmt-rx_ln-fail"
		diag.Message = fmt.Sprintf("%d Rx-lane tested; %d failed.", lncnt, failcnt)
	}

	stepArti := &ocppb.TestStepArtifact{
		Artifact:   &ocppb.TestStepArtifact_Diagnosis{diag},
		TestStepId: r.hwinfo,
	}
	outArti := &ocppb.OutputArtifact{
		Artifact: &ocppb.OutputArtifact_TestStepArtifact{stepArti},
	}
	outputArtifact(outArti)
	return lanes
}

// outputLaneError streams an OCP error artifact for a lane that failed early.
func (r *receiver) outputLaneError(ln *Lane, err error) {
	ocpErr := &ocppb.Error{
		Symptom: "pcie-lane-execution-error",
		Message: fmt.Sprintf("Lane %d failed early: %v", ln.laneNumber, err),
	}
	stepArti := &ocppb.TestStepArtifact{
		Artifact:   &ocppb.TestStepArtifact_Error{ocpErr},
		TestStepId: r.hwinfo,
	}
	outArti := &ocppb.OutputArtifact{
		Artifact: &ocppb.OutputArtifact_TestStepArtifact{stepArti},
	}
	outputArtifact(outArti)
}

// GatherResult stuffs test results into proto messages.
func (ln *Lane) GatherResult() *lmtpb.LinkMargin_Lane {
	if ln.lane == nil {
		return nil
	}
	ln.lane.LaneNumber = ln.laneNumber
	ln.lane.Receiver = ln.rec
	if ln.Tspec != nil {
		ln.lane.Tspec = ln.Tspec
		ln.lane.TimingMargins = ln.tsteps
		if !ln.tSkipped {
			ln.lane.EyeWidth = &ln.eyeWidth
		}
		if ln.eyeWidthSteps != nil {
			ln.lane.EyeWidthSteps = proto.Uint32(*ln.eyeWidthSteps)
		}
	}
	if ln.Vspec != nil {
		ln.lane.Vspec = ln.Vspec
		ln.lane.VoltageMargins = ln.vsteps
		if !ln.vSkipped {
			ln.lane.EyeHeight = &ln.eyeHeight
		}
		if ln.eyeHeightSteps != nil {
			ln.lane.EyeHeightSteps = proto.Uint32(*ln.eyeHeightSteps)
		}
	}
	ln.lane.LaneParameter = ln.param
	ln.lane.ExtraInfo = &ln.msg
	ln.lane.Pass = &ln.Pass
	return ln.lane
}

// /////////////////////////////////////////////////////////////////////////////////////////////////
// The ASPM Control field of the Link Control register must be set to 00b
// (Disabled) in both the Downstream Port and Upstream Port.
// The state of the Hardware Autonomous Speed Disable bit of the Link Control 2
// register and the Hardware Autonomous Width Disable bit of the Link Control
// register must be saved to be restored later in this procedure.
// If writeable, the Hardware Autonomous Speed Disable bit of the Link Control 2
// register must be Set in both the Downstream Port and Upstream Port.
// If writeable, the Hardware Autonomous Width Disable bit of the Link Control
// register must be Set in both the	Downstream Port and Upstream Port.

// prepLink saves the state of the Hardware Autonomous Speed Disable and
// the Hardware Autonomous Width Disable, and clears the ASPM control.
func (lt *linktest) prepLink() {
	for _, p := range [2]*port{lt.dsp, lt.usp} {
		addr := p.pcieCapOffset + C.PCI_EXP_LNKCTL
		val := pci.ReadWord(p.dev, addr)
		p.hawd = (val & C.PCI_EXP_LNKCTL_HWAUTWD) != 0
		val = val | C.PCI_EXP_LNKCTL_HWAUTWD
		val = val &^ C.PCI_EXP_LNKCTL_ASPM
		pci.WriteWord(p.dev, addr, val)

		addr = p.pcieCapOffset + C.PCI_EXP_LNKCTL2
		val = pci.ReadWord(p.dev, addr)
		p.hasd = (val & C.PCI_EXP_LNKCTL2_SPEED_DIS) != 0
		val = val | C.PCI_EXP_LNKCTL2_SPEED_DIS
		pci.WriteWord(p.dev, addr, val)
	}
}

// restoreLink restores the state of the Hardware Autonomous Speed Disable and
// the Hardware Autonomous Width Disable.
// When the margin testing procedure is completed, the state of the
// Hardware Autonomous Speed Disable bit and the Hardware Autonomous Width
// Disable bit must be restored to the previously saved values.
func (lt *linktest) restoreLink() {
	for _, p := range [2]*port{lt.dsp, lt.usp} {
		addr := p.pcieCapOffset + C.PCI_EXP_LNKCTL
		val := pci.ReadWord(p.dev, addr)
		if p.hawd {
			val = val | C.PCI_EXP_LNKCTL_HWAUTWD
		} else {
			val = val &^ C.PCI_EXP_LNKCTL_HWAUTWD
		}
		pci.WriteWord(p.dev, addr, val)

		addr = p.pcieCapOffset + C.PCI_EXP_LNKCTL2
		val = pci.ReadWord(p.dev, addr)
		if p.hasd {
			val = val | C.PCI_EXP_LNKCTL2_SPEED_DIS
		} else {
			val = val &^ C.PCI_EXP_LNKCTL2_SPEED_DIS
		}
		pci.WriteWord(p.dev, addr, val)
	}
}

// linkRepr formats BDF and Receiver for TestSpec logs.
func linkRepr(dev pci.Dev, rec lmtpb.LinkMargin_ReceiverEnum) string {
	bdfStr := dev.BDFString()
	rxStr := strings.TrimPrefix(rec.String(), "R_")
	return fmt.Sprintf("BDF[%s]; Rx[%s]", bdfStr, rxStr)
}

// rxRepr formats BDF and Receiver for receiver-wide logs.
func (r *receiver) rxRepr() string {
	bdfStr := "unknown"
	if r != nil && r.port != nil {
		bdfStr = r.port.dev.BDFString()
	}
	rxStr := "unknown"
	if r != nil {
		rxStr = strings.TrimPrefix(r.rec.String(), "R_")
	}
	return fmt.Sprintf("BDF[%s]; Rx[%s]", bdfStr, rxStr)
}
