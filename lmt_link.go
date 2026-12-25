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

// Link-level procedures, including parallel lane margining and synchronization.

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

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

// marginReadyTimeout and marginReadyPollInterval bound polling of Margining
// Ready (PCIe 6.4 Section 7.7.10.3, Table 7-114). Tests may shorten them.
var (
	marginReadyTimeout      = 100 * time.Millisecond
	marginReadyPollInterval = time.Millisecond

	// hawdInitWait, hawdTrainTimeout, and hawdPollInterval bound waiting for
	// link width upconfigure after setting HAWD (PCIe 6.4 Sections 4.2.4 and 4.2.6.7).
	hawdInitWait     = 2 * time.Millisecond
	hawdTrainTimeout = 100 * time.Millisecond
	hawdPollInterval = time.Millisecond
)

// marginLink margins the link according to the TestSpecs, one receiver at a time, in Receiver
// Number order. Each receiver margins its lanes in parallel or in turn.
func (lt *linktest) marginLink() error {
	lt.prepLink()
	defer lt.restoreLink()
	// Creates and initializes lanes under each receiver port, only when it's specified and
	// ready to be tested.
	// Collects only those lanes to be tested in an array slice.
	cfg := lt.pb
	// Reads if retimer presents
	addr := lt.dsp.pcieCapOffset + pci.ExpLnkSta2
	val := readWord(lt.dsp.dev, addr)
	targeted := targetedReceivers(cfg.GetTestSpecs())
	// Verify Margining Ready once per targeted port before any LMR Lane Control writes
	// (PCIe 6.4 Section 7.7.10.3, Table 7-114). Skip DSP polling if only absent
	// retimer receivers are targeted.
	retimer0 := (val & pci.ExpLnkSta2Retimer) != 0
	retimer1 := (val & pci.ExpLnkSta2TwoRetimers) != 0
	dspTargeted := targeted[lmtpb.LinkMargin_R_DSP_A1] ||
		(retimer0 && (targeted[lmtpb.LinkMargin_R_RTU_B2] || targeted[lmtpb.LinkMargin_R_RTD_C3])) ||
		(retimer1 && (targeted[lmtpb.LinkMargin_R_RTU_D4] || targeted[lmtpb.LinkMargin_R_RTD_E5]))
	if dspTargeted {
		lt.waitMarginingReady(lt.dsp)
	}
	if targeted[lmtpb.LinkMargin_R_USP_F6] {
		lt.waitMarginingReady(lt.usp)
	}
	// Receiver ports and lanes initialization (only for targeted receivers).
	for i := range lt.allRx {
		if targeted[i] {
			lt.allRx[i] = createReceiver(lt, lmtpb.LinkMargin_ReceiverEnum(i), val)
		}
	}

	// Enlists the test specs from config.
	var skipped [ReceiverEnumSize]bool
	for _, spec := range cfg.GetTestSpecs() {
		if spec.GetReceiver() == lmtpb.LinkMargin_R_BROADCAST0 ||
			spec.GetReceiver() == lmtpb.LinkMargin_R_RESERVED {
			log.Warningf("%s: Illegal test_specs receiver: %s. The test_spec is ignored.",
				linkRepr(lt.usp.dev, spec.GetReceiver()), spec.GetReceiver().String())
			continue
		}
		if spec.GetAspect() != lmtpb.LinkMargin_M_VOLTAGE &&
			spec.GetAspect() != lmtpb.LinkMargin_M_TIMING {
			log.Warningf("%s: The test_spec is missing the aspect (T or V). The test_spec is ignored.",
				linkRepr(lt.usp.dev, spec.GetReceiver()))
			continue
		}

		rxpt := lt.allRx[spec.GetReceiver()]
		if rxpt == nil {
			log.Warningf("%s: The test_specs receiver: %s is not present on the link. The test_spec is ignored.",
				linkRepr(lt.usp.dev, spec.GetReceiver()), spec.GetReceiver().String())
			continue
		}
		if !rxpt.port.isLMRReady() {
			if !skipped[rxpt.rec] {
				skipped[rxpt.rec] = true
				lt.skipUnreadyReceiver(rxpt)
			}
			continue
		}

		rxpt.testReady = true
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

	if err := lt.validateBoundedExpReceivers(); err != nil {
		return err
	}

	const numLanes = 16 // estimated array-initial-size of lanes per port.
	lanes := make([]*lmtpb.LinkMargin_Lane, 0, maxRxPerLink*numLanes)
	// lt.allRx is indexed by Receiver Number.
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
			Artifact:   &ocppb.TestStepArtifact_TestStepStart{TestStepStart: stepStart},
			TestStepId: r.hwinfo,
		}
		outArti := &ocppb.OutputArtifact{
			Artifact: &ocppb.OutputArtifact_TestStepArtifact{TestStepArtifact: stepArti},
		}
		outputArtifact(outArti)

		r.marginLanes()

		// Checks if the link is still at the same width and speed.
		addr := r.port.pcieCapOffset + pci.ExpLnkSta
		val := readWord(r.port.dev, addr)
		width := uint32((val & pci.ExpLnkStaWidthMask) >> LinkStatusWidthPos)
		gen := uint32(val & pci.ExpLnkStaSpeedMask)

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
			Artifact: &ocppb.OutputArtifact_TestStepArtifact{TestStepArtifact: stepArti},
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
			Artifact: &ocppb.OutputArtifact_TestStepArtifact{TestStepArtifact: stepArti},
		}
		outputArtifact(outArti)

		lanes = append(lanes, r.diagnoseLanes(linkcheck, gen, width)...)

		// OCP TestStepEnd
		stepEnd := &ocppb.TestStepEnd{
			Status: ocppb.TestRunEnd_COMPLETE,
		}
		stepArti = &ocppb.TestStepArtifact{
			Artifact:   &ocppb.TestStepArtifact_TestStepEnd{TestStepEnd: stepEnd},
			TestStepId: r.hwinfo,
		}
		outArti = &ocppb.OutputArtifact{
			Artifact: &ocppb.OutputArtifact_TestStepArtifact{TestStepArtifact: stepArti},
		}
		outputArtifact(outArti)
	}

	lt.pb.ReceiverLanes = lanes
	return nil
}

// validateBoundedExpReceivers verifies that every receiver scheduled for
// SEARCH_MODE_BOUNDED_EXP supports an independent error sampler before any
// margin commands are issued on the link.
func (lt *linktest) validateBoundedExpReceivers() error {
	for _, r := range lt.allRx {
		if r == nil || !r.testReady || r.parallel {
			continue
		}
		if !slices.ContainsFunc(r.lanes, func(ln *Lane) bool {
			return ln.Tspec.GetSearchMode() == lmtpb.LinkMargin_TestSpec_SEARCH_MODE_BOUNDED_EXP ||
				ln.Vspec.GetSearchMode() == lmtpb.LinkMargin_TestSpec_SEARCH_MODE_BOUNDED_EXP
		}) {
			continue
		}
		message := fmt.Sprintf("%s: SEARCH_MODE_BOUNDED_EXP requires independent error sampler", r.rxRepr())
		log.Errorf("%s", message)
		fullMessage := lt.pb.GetMessage() + message + " | "
		lt.pb.Message = &fullMessage
		outputArtifact(&ocppb.OutputArtifact{
			Artifact: &ocppb.OutputArtifact_TestRunArtifact{
				TestRunArtifact: &ocppb.TestRunArtifact{
					Artifact: &ocppb.TestRunArtifact_Error{
						Error: &ocppb.Error{
							Symptom: "pcie-bounded-exp-unsupported",
							Message: message,
						},
					},
				},
			},
		})
		return errors.New(message)
	}
	return nil
}

// createReceiver creates the receiver rxEnum of the link lt, and initializes its lanes.
// dspLnkSta2 is the DSP Link Status 2 register, which tells which retimers are present.
// It returns nil for the broadcast and reserved receiver numbers, and for the receivers
// of an absent retimer.
func createReceiver(lt *linktest, rxEnum lmtpb.LinkMargin_ReceiverEnum, dspLnkSta2 uint16) *receiver {
	retimer0 := (dspLnkSta2 & pci.ExpLnkSta2Retimer) != 0
	retimer1 := (dspLnkSta2 & pci.ExpLnkSta2TwoRetimers) != 0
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
	// Other than the USP, all retimer and DSP receivers run from the DSP port.
	if rxpt.rec == lmtpb.LinkMargin_R_USP_F6 {
		rxpt.port = lt.usp
	} else {
		rxpt.port = lt.dsp
	}
	rxpt.hwinfo = "BDF=" + rxpt.port.dev.BDFString() + ";RX=" + strings.TrimPrefix(rxpt.rec.String(), "R_")
	rxpt.linkwg = lt.wg
	rxpt.rxwg = new(sync.WaitGroup)
	// Guard lane initialization and probing on a ready port with a valid
	// extended-capability offset so ports lacking LMR (lmrAddr == 0) or marked
	// unready do not receive config-space writes to standard PCI headers, BARs,
	// or capabilities here.
	// Probing is per-receiver (matching pcilmr), so receivers sharing lt.dsp (A1 and
	// retimers B2..E5) are probed independently.
	if rxpt.port.isLMRReady() && rxpt.port.width > 0 {
		rxpt.lanes = make([]*Lane, rxpt.port.width)
		for i := range rxpt.lanes {
			rxpt.lanes[i] = new(Lane)
			rxpt.lanes[i].Init(lt.pb, rxpt.port.dev, i, rxpt.port.lmrAddr,
				rxpt.rec, rxpt.port.speed, rxpt.rxwg, rxpt.linkwg, rxpt)
		}
		// Run lanes in parallel if the receiver lane has independent error sampler.
		var err error
		if rxpt.parallel, err = rxpt.lanes[0].GetIndErrorSampler(); err != nil &&
			!errors.Is(err, errTrailingNoCmd) &&
			rxpt.port.maxWidth > rxpt.port.width &&
			isValidPCIeLinkWidth(rxpt.port.maxWidth) {
			// On a link narrower than its maximum width, lane reversal anchors logical
			// lane 0 at LMR register (maxWidth - 1) instead of 0 (PCIe 6.4 sections
			// 4.2.7.3.2.2 and 7.7.10). Probe that register and remap active logical lanes
			// downward if it answers cleanly.
			topLane := int(rxpt.port.maxWidth) - 1
			if lmrLaneAddr(rxpt.port.lmrAddr, topLane) <= pci.ExtConfigSpaceSize-4 {
				probe := new(Lane)
				probe.Init(lt.pb, rxpt.port.dev, topLane, rxpt.port.lmrAddr,
					rxpt.rec, rxpt.port.speed, rxpt.rxwg, rxpt.linkwg, rxpt)
				// Require a clean probe (probeErr == nil, ignoring even errTrailingNoCmd)
				// before remapping away from slot 0; drop probeErr so LinkMargin.message
				// preserves the primary slot-0 failure if topLane also fails.
				if parallel, probeErr := probe.GetIndErrorSampler(); probeErr == nil {
					rxpt.parallel = parallel
					err = nil
					for i, ln := range rxpt.lanes {
						ln.setLMRLane(rxpt.port.lmrAddr, topLane-i)
					}
					info := fmt.Sprintf("Info: %s: Lane reversal detected (width=%d, max_width=%d); logical lanes 0..%d map to LMR registers %d..%d | ",
						rxpt.rxRepr(), rxpt.port.width, rxpt.port.maxWidth, rxpt.port.width-1, topLane, topLane-int(rxpt.port.width)+1)
					log.Info(info)
					message := lt.pb.GetMessage() + info
					lt.pb.Message = &message
				} else {
					log.V(1).Infof("%s: Top-lane reversal probe at LMR register %d failed: %v",
						rxpt.rxRepr(), topLane, probeErr)
				}
			}
		}
		if err != nil {
			message := lt.pb.GetMessage() + err.Error() + " | "
			lt.pb.Message = &message
		}
	}
	// Registers the margin hooks.
	rxpt.marginHooks = buildMarginHooks(rxpt)
	return rxpt
}

// isValidPCIeLinkWidth reports whether w is a defined Maximum Link Width
// encoding in PCIe 6.4 section 7.5.3.6 (Table 7-23).
func isValidPCIeLinkWidth(w uint32) bool {
	switch w {
	case 1, 2, 4, 8, 16:
		return true
	default:
		return false
	}
}

// targetedReceivers returns which valid receivers (1..6) are targeted by at
// least one TestSpec with a valid aspect.
func targetedReceivers(specs []*lmtpb.LinkMargin_TestSpec) [ReceiverEnumSize]bool {
	var targeted [ReceiverEnumSize]bool
	for _, spec := range specs {
		rec := spec.GetReceiver()
		if rec <= lmtpb.LinkMargin_R_BROADCAST0 || rec >= lmtpb.LinkMargin_R_RESERVED {
			continue
		}
		if spec.GetAspect() != lmtpb.LinkMargin_M_VOLTAGE &&
			spec.GetAspect() != lmtpb.LinkMargin_M_TIMING {
			continue
		}
		targeted[rec] = true
	}
	return targeted
}

// waitMarginingReady verifies that Margining Ready (LMR Port Status bit 0) is
// Set before any Margining Lane Control register is written, polling up to
// marginReadyTimeout (100 ms per PCIe 6.4 Section 7.7.10.3, Table 7-114).
func (lt *linktest) waitMarginingReady(p *port) {
	if !p.isLMRReady() {
		return
	}
	markNotReady := func(reason string) {
		p.testReady = false
		p.notReadySymptom = "pcie-lmr-not-ready"
		p.notReadyReason = reason
		log.Errorf("%s: %s", p.dev.BDFString(), reason)
		full := lt.pb.GetMessage() + fmt.Sprintf("Error: %s: %s | ", p.dev.BDFString(), reason)
		lt.pb.Message = &full
	}
	deadline := time.Now().Add(marginReadyTimeout)
	for {
		sts := readWord(p.dev, p.lmrAddr+pci.LMRPortSta)
		if sts == 0xFFFF {
			markNotReady(fmt.Sprintf("Margining Port Status read returned 0xFFFF at offset 0x%x", p.lmrAddr+pci.LMRPortSta))
			return
		}
		if sts&pci.LMRPortStaReady != 0 {
			return
		}
		if !time.Now().Before(deadline) {
			portCap := readWord(p.dev, p.lmrAddr+pci.LMRPortCap)
			reason := fmt.Sprintf("Margining Ready bit is Clear after %v (LMRPortSta=0x%04x, LMRPortCap=0x%04x)",
				marginReadyTimeout, sts, portCap)
			if portCap != 0xFFFF && portCap&pci.LMRPortCapDriverSW != 0 && sts&pci.LMRPortStaSWReady == 0 {
				reason = fmt.Sprintf("Margining Ready and Margining Software Ready are Clear with Margining uses Driver Software Set after %v (LMRPortSta=0x%04x, LMRPortCap=0x%04x)",
					marginReadyTimeout, sts, portCap)
			}
			markNotReady(reason)
			return
		}
		time.Sleep(marginReadyPollInterval)
	}
}

// skipUnreadyReceiver logs a warning, appends to LinkMargin.message, and emits
// an OCP step error artifact when a targeted receiver's port is not LMR-ready.
func (lt *linktest) skipUnreadyReceiver(r *receiver) {
	symptom := r.port.notReadySymptom
	if symptom == "" {
		symptom = "pcie-lmr-not-supported"
	}
	reason := r.port.notReadyReason
	if reason == "" {
		reason = fmt.Sprintf("port lacks LMR capability (lmrAddr=0x%x)", r.port.lmrAddr)
	}
	log.Warningf("%s: Skipping receiver: %s.", r.rxRepr(), reason)
	fullMessage := lt.pb.GetMessage() + fmt.Sprintf("Warning: %s: Skipping receiver: %s | ", r.rxRepr(), reason)
	lt.pb.Message = &fullMessage

	outputArtifact(&ocppb.OutputArtifact{
		Artifact: &ocppb.OutputArtifact_TestStepArtifact{
			TestStepArtifact: &ocppb.TestStepArtifact{
				Artifact:   &ocppb.TestStepArtifact_TestStepStart{TestStepStart: &ocppb.TestStepStart{Name: "LMT@" + r.hwinfo}},
				TestStepId: r.hwinfo,
			},
		},
	})
	outputArtifact(&ocppb.OutputArtifact{
		Artifact: &ocppb.OutputArtifact_TestStepArtifact{
			TestStepArtifact: &ocppb.TestStepArtifact{
				Artifact: &ocppb.TestStepArtifact_Error{
					Error: &ocppb.Error{
						Symptom: symptom,
						Message: fmt.Sprintf("Skipping %s: %s", r.rxRepr(), reason),
					},
				},
				TestStepId: r.hwinfo,
			},
		},
	})
	outputArtifact(&ocppb.OutputArtifact{
		Artifact: &ocppb.OutputArtifact_TestStepArtifact{
			TestStepArtifact: &ocppb.TestStepArtifact{
				Artifact:   &ocppb.TestStepArtifact_TestStepEnd{TestStepEnd: &ocppb.TestStepEnd{Status: ocppb.TestRunEnd_ERROR}},
				TestStepId: r.hwinfo,
			},
		},
	})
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
		Artifact:   &ocppb.TestStepArtifact_Diagnosis{Diagnosis: diag},
		TestStepId: r.hwinfo,
	}
	outArti := &ocppb.OutputArtifact{
		Artifact: &ocppb.OutputArtifact_TestStepArtifact{TestStepArtifact: stepArti},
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
		Artifact:   &ocppb.TestStepArtifact_Error{Error: ocpErr},
		TestStepId: r.hwinfo,
	}
	outArti := &ocppb.OutputArtifact{
		Artifact: &ocppb.OutputArtifact_TestStepArtifact{TestStepArtifact: stepArti},
	}
	outputArtifact(outArti)
}

// GatherResult stuffs test results into proto messages.
func (ln *Lane) GatherResult() *lmtpb.LinkMargin_Lane {
	if ln.lane == nil {
		return nil
	}
	ln.lane.LaneNumber = ln.laneNumber
	if ln.hasLMRLaneIndex && ln.lmrLaneIndex != ln.laneNumber {
		idx := ln.lmrLaneIndex
		ln.lane.LmrLaneIndex = &idx
	} else {
		ln.lane.LmrLaneIndex = nil
	}
	ln.lane.Receiver = ln.rec
	if ln.Tspec != nil {
		ln.lane.Tspec = ln.Tspec
		ln.lane.TimingMargins = ln.tsteps
		if !ln.tSkipped {
			ln.lane.EyeWidth = &ln.eyeWidth
		}
	}
	if ln.Vspec != nil {
		ln.lane.Vspec = ln.Vspec
		ln.lane.VoltageMargins = ln.vsteps
		if !ln.vSkipped {
			ln.lane.EyeHeight = &ln.eyeHeight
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
// the Hardware Autonomous Width Disable, clears ASPM control, waits for any
// HAWD-triggered link width upsize to settle, and refreshes cached link width
// and speed from ExpLnkSta.
func (lt *linktest) prepLink() {
	hawdEnabled := false
	for _, p := range [2]*port{lt.dsp, lt.usp} {
		addr := p.pcieCapOffset + pci.ExpLnkCtl
		val := readWord(p.dev, addr)
		p.hawd = (val & pci.ExpLnkCtlHWAutWD) != 0
		val = val | pci.ExpLnkCtlHWAutWD
		val = val &^ pci.ExpLnkCtlASPMMask
		writeWord(p.dev, addr, val)
		if !p.hawd {
			// Confirm HAWD is writable (hardwired 0b means autonomous width change is unimplemented,
			// PCIe 6.4 Sections 4.2.18.4 and 7.5.3.7).
			if rb := readWord(p.dev, addr); rb != 0xFFFF && rb&pci.ExpLnkCtlHWAutWD != 0 {
				hawdEnabled = true
			}
		}

		addr = p.pcieCapOffset + pci.ExpLnkCtl2
		val = readWord(p.dev, addr)
		p.hasd = (val & pci.ExpLnkCtl2SpeedDis) != 0
		val = val | pci.ExpLnkCtl2SpeedDis
		writeWord(p.dev, addr, val)
	}
	if hawdEnabled && lt.linkMayUpsize() {
		time.Sleep(hawdInitWait)
		lt.waitLinkTrainingClear()
	}
	lt.refreshLinkStatus()
}

// linkMayUpsize reports whether the link is narrower than its maximum
// configured width (or maximum width is unknown), so setting HAWD could trigger
// an upsize via L0p or Link Upconfigure (PCIe 6.4 Sections 4.2.4 and 4.2.6.7).
func (lt *linktest) linkMayUpsize() bool {
	var maxLinkWidth uint32
	switch {
	case lt.dsp.maxWidth > 0 && lt.usp.maxWidth > 0:
		maxLinkWidth = min(lt.dsp.maxWidth, lt.usp.maxWidth)
	case lt.dsp.maxWidth > 0:
		maxLinkWidth = lt.dsp.maxWidth
	case lt.usp.maxWidth > 0:
		maxLinkWidth = lt.usp.maxWidth
	}
	return maxLinkWidth == 0 || lt.dsp.width < maxLinkWidth || lt.usp.width < maxLinkWidth
}

// waitLinkTrainingClear polls the Downstream Port Link Status Link Training bit
// (bit 11, PCIe 6.4 Section 7.5.3.8 Table 7-26) until it clears, 0xFFFF is read,
// or hawdTrainTimeout elapses.
func (lt *linktest) waitLinkTrainingClear() {
	deadline := time.Now().Add(hawdTrainTimeout)
	addr := lt.dsp.pcieCapOffset + pci.ExpLnkSta
	for {
		sts := readWord(lt.dsp.dev, addr)
		if sts == 0xFFFF || sts&pci.ExpLnkStaTrain == 0 || !time.Now().Before(deadline) {
			return
		}
		time.Sleep(hawdPollInterval)
	}
}

// refreshLinkStatus re-reads ExpLnkSta on DSP and USP after prepLink so
// receiver lane creation and post-margin checks reflect any HAWD-triggered
// width or speed change.
func (lt *linktest) refreshLinkStatus() {
	markNotReady := func(p *port, reason string) {
		p.testReady = false
		p.notReadySymptom = "pcie-link-not-ready"
		p.notReadyReason = reason
		log.Errorf("%s: %s", p.dev.BDFString(), reason)
		full := lt.pb.GetMessage() + fmt.Sprintf("Error: %s: %s | ", p.dev.BDFString(), reason)
		lt.pb.Message = &full
	}
	for _, p := range [2]*port{lt.dsp, lt.usp} {
		addr := p.pcieCapOffset + pci.ExpLnkSta
		val := readWord(p.dev, addr)
		if val == 0xFFFF {
			markNotReady(p, fmt.Sprintf("Link Status read returned 0xFFFF after prepLink at offset 0x%x", addr))
			continue
		}
		if p == lt.dsp && val&pci.ExpLnkStaTrain != 0 {
			reason := fmt.Sprintf("Link Training bit still Set after prepLink (ExpLnkSta=0x%04x)", val)
			markNotReady(lt.dsp, reason)
			markNotReady(lt.usp, reason)
			return
		}
		newWidth := uint32((val & pci.ExpLnkStaWidthMask) >> LinkStatusWidthPos)
		newGen := uint32(val & pci.ExpLnkStaSpeedMask)
		newSpeed, validSpeed := genToSpeed(newGen)
		if newWidth != p.width || newGen != p.gen {
			info := fmt.Sprintf("Info: %s: Link status refreshed after prepLink: gen%dx%d -> gen%dx%d | ",
				p.dev.BDFString(), p.gen, p.width, newGen, newWidth)
			log.Info(info)
			full := lt.pb.GetMessage() + info
			lt.pb.Message = &full
		}
		p.width = newWidth
		p.gen = newGen
		p.speed = newSpeed
		if newWidth == 0 || !validSpeed {
			markNotReady(p, fmt.Sprintf("link status after prepLink is invalid for LMR (gen%dx%d)", newGen, newWidth))
		}
	}
}

// restoreLink restores the state of the Hardware Autonomous Speed Disable and
// the Hardware Autonomous Width Disable.
// When the margin testing procedure is completed, the state of the
// Hardware Autonomous Speed Disable bit and the Hardware Autonomous Width
// Disable bit must be restored to the previously saved values.
func (lt *linktest) restoreLink() {
	for _, p := range [2]*port{lt.dsp, lt.usp} {
		addr := p.pcieCapOffset + pci.ExpLnkCtl
		val := readWord(p.dev, addr)
		if p.hawd {
			val = val | pci.ExpLnkCtlHWAutWD
		} else {
			val = val &^ pci.ExpLnkCtlHWAutWD
		}
		writeWord(p.dev, addr, val)

		addr = p.pcieCapOffset + pci.ExpLnkCtl2
		val = readWord(p.dev, addr)
		if p.hasd {
			val = val | pci.ExpLnkCtl2SpeedDis
		} else {
			val = val &^ pci.ExpLnkCtl2SpeedDis
		}
		writeWord(p.dev, addr, val)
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
