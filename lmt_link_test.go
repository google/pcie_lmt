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
	"bytes"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	ocppb "ocpdiag/results_go_proto"
	lmtpb "lmt_go.proto"
	pci "pciutils"
)

func TestCreateReceiver(t *testing.T) {
	testCases := []struct {
		name    string
		rec     lmtpb.LinkMargin_ReceiverEnum
		lnkSta2 uint16
		// indErrorSampler is the capability in the Report response, and noReport
		// leaves the Report command unanswered.
		indErrorSampler bool
		noReport        bool
		wantNil      bool
		wantUSP      bool
		wantHwinfo   string
		wantLanes    int
		wantParallel bool
		wantMessage  string
	}{
		{
			name:    "broadcast",
			rec:     lmtpb.LinkMargin_R_BROADCAST0,
			lnkSta2: pci.ExpLnkSta2Retimer | pci.ExpLnkSta2TwoRetimers,
			wantNil: true,
		},
		{
			name:    "reserved",
			rec:     lmtpb.LinkMargin_R_RESERVED,
			lnkSta2: pci.ExpLnkSta2Retimer | pci.ExpLnkSta2TwoRetimers,
			wantNil: true,
		},
		{
			name:    "B2 without retimer",
			rec:     lmtpb.LinkMargin_R_RTU_B2,
			wantNil: true,
		},
		{
			name:            "B2 with retimer",
			rec:             lmtpb.LinkMargin_R_RTU_B2,
			lnkSta2:         pci.ExpLnkSta2Retimer,
			indErrorSampler: true,
			wantHwinfo:      "BDF=invalid;RX=RTU_B2",
			wantLanes:       4,
			wantParallel:    true,
		},
		{
			name:    "D4 without 2 retimers",
			rec:     lmtpb.LinkMargin_R_RTU_D4,
			lnkSta2: pci.ExpLnkSta2Retimer,
			wantNil: true,
		},
		{
			name:       "D4 with 2 retimers",
			rec:        lmtpb.LinkMargin_R_RTU_D4,
			lnkSta2:    pci.ExpLnkSta2Retimer | pci.ExpLnkSta2TwoRetimers,
			wantHwinfo: "BDF=invalid;RX=RTU_D4",
			wantLanes:  4,
		},
		{
			name:            "DSP_A1",
			rec:             lmtpb.LinkMargin_R_DSP_A1,
			indErrorSampler: true,
			wantHwinfo:      "BDF=invalid;RX=DSP_A1",
			wantLanes:       4,
			wantParallel:    true,
		},
		{
			name:            "USP_F6",
			rec:             lmtpb.LinkMargin_R_USP_F6,
			indErrorSampler: true,
			wantUSP:         true,
			wantHwinfo:      "BDF=invalid;RX=USP_F6",
			wantLanes:       2,
			wantParallel:    true,
		},
		{
			name:        "Report not answered",
			rec:         lmtpb.LinkMargin_R_DSP_A1,
			noReport:    true,
			wantHwinfo:  "BDF=invalid;RX=DSP_A1",
			wantLanes:   4,
			wantMessage: "LMR command failed",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// The fake LMR echoes every command, except that it answers a Report
			// command with the control capabilities.
			var last uint16
			origRead, origWrite := readWord, writeWord
			t.Cleanup(func() { readWord, writeWord = origRead, origWrite })
			writeWord = func(_ pci.Dev, _ int32, val uint16) { last = val }
			readWord = func(_ pci.Dev, addr int32) uint16 {
				if last>>3&0x7 != MarginTypeReport {
					return last
				}
				if tc.noReport {
					return 0x9c38 // NoCmd
				}
				var caps uint16
				if tc.indErrorSampler {
					caps = MskIndErrorSampler
				}
				return caps<<8 | last&0xff
			}
			lt := &linktest{
				usp: &port{width: 2, lmrAddr: 0x100},
				dsp: &port{width: 4, lmrAddr: 0x100},
				pb:  &lmtpb.LinkMargin{},
				wg:  new(sync.WaitGroup),
			}

			rx := createReceiver(lt, tc.rec, tc.lnkSta2)

			if tc.wantNil {
				if rx != nil {
					t.Errorf("createReceiver(%s, 0x%04x) = %+v, want nil", tc.rec, tc.lnkSta2, rx)
				}
				return
			}
			if rx == nil {
				t.Fatalf("createReceiver(%s, 0x%04x) = nil, want a receiver", tc.rec, tc.lnkSta2)
			}
			wantPort := lt.dsp
			if tc.wantUSP {
				wantPort = lt.usp
			}
			if rx.port != wantPort {
				t.Errorf("createReceiver(%s) port = %p, want %p", tc.rec, rx.port, wantPort)
			}
			if rx.rec != tc.rec {
				t.Errorf("createReceiver(%s) rec = %s, want %s", tc.rec, rx.rec, tc.rec)
			}
			if rx.hwinfo != tc.wantHwinfo {
				t.Errorf("createReceiver(%s) hwinfo = %q, want %q", tc.rec, rx.hwinfo, tc.wantHwinfo)
			}
			if len(rx.lanes) != tc.wantLanes {
				t.Errorf("createReceiver(%s) has %d lanes, want %d", tc.rec, len(rx.lanes), tc.wantLanes)
			}
			if rx.parallel != tc.wantParallel {
				t.Errorf("createReceiver(%s) parallel = %t, want %t", tc.rec, rx.parallel, tc.wantParallel)
			}
			wantHooks := []MarginHook{ocpWriter}
			if !slices.Equal(rx.marginHooks, wantHooks) {
				t.Errorf("createReceiver(%s) marginHooks = %v, want %v", tc.rec, rx.marginHooks, wantHooks)
			}
			msg := lt.pb.GetMessage()
			if tc.wantMessage == "" && msg != "" {
				t.Errorf("createReceiver(%s) set message %q, want none", tc.rec, msg)
			}
			if tc.wantMessage != "" && !strings.Contains(msg, tc.wantMessage) {
				t.Errorf("createReceiver(%s) message = %q, want it to contain %q", tc.rec, msg, tc.wantMessage)
			}
		})
	}
}

func TestCreateReceiverLaneReversal(t *testing.T) {
	testCases := []struct {
		name            string
		rec             lmtpb.LinkMargin_ReceiverEnum
		width           uint32
		maxWidth        uint32
		activeLanes     func(uint32) bool
		indErrorSampler bool
		wantReversed    bool
		wantParallel    bool
		wantProbedLane  *uint32 // If non-nil, asserts whether this lane received any command.
		wantProbed      bool
		wantMsgSubstr   string
		wantNoMsgSubstr string
	}{
		{
			name:            "degraded x8 reversed without ind error sampler",
			rec:             lmtpb.LinkMargin_R_USP_F6,
			width:           8,
			maxWidth:        16,
			activeLanes:     func(l uint32) bool { return l >= 8 && l <= 15 },
			indErrorSampler: false,
			wantReversed:    true,
			wantParallel:    false,
			wantMsgSubstr:   "Lane reversal detected (width=8, max_width=16); logical lanes 0..7 map to LMR registers 15..8",
			wantNoMsgSubstr: "LMR command failed",
		},
		{
			name:            "degraded x8 reversed with ind error sampler",
			rec:             lmtpb.LinkMargin_R_DSP_A1,
			width:           8,
			maxWidth:        16,
			activeLanes:     func(l uint32) bool { return l >= 8 && l <= 15 },
			indErrorSampler: true,
			wantReversed:    true,
			wantParallel:    true,
			wantMsgSubstr:   "Lane reversal detected",
			wantNoMsgSubstr: "LMR command failed",
		},
		{
			name:            "degraded x8 normal order skips top-lane probe",
			rec:             lmtpb.LinkMargin_R_USP_F6,
			width:           8,
			maxWidth:        16,
			activeLanes:     func(l uint32) bool { return l <= 7 },
			indErrorSampler: true,
			wantReversed:    false,
			wantParallel:    true,
			wantProbedLane:  proto.Uint32(15),
			wantProbed:      false,
		},
		{
			name:            "degraded x8 neither end responds keeps original mapping",
			rec:             lmtpb.LinkMargin_R_USP_F6,
			width:           8,
			maxWidth:        16,
			activeLanes:     func(uint32) bool { return false },
			wantReversed:    false,
			wantProbedLane:  proto.Uint32(15),
			wantProbed:      true,
			wantMsgSubstr:   "LMR command failed",
			wantNoMsgSubstr: "Lane reversal",
		},
		{
			name:            "degraded x8 with out-of-range maxWidth skips probe",
			rec:             lmtpb.LinkMargin_R_DSP_A1,
			width:           8,
			maxWidth:        63,
			activeLanes:     func(uint32) bool { return false },
			wantReversed:    false,
			wantProbedLane:  proto.Uint32(62),
			wantProbed:      false,
			wantMsgSubstr:   "LMR command failed",
			wantNoMsgSubstr: "Lane reversal",
		},
		{
			name:            "full width x16 skips top-lane probe on lane 0 error",
			rec:             lmtpb.LinkMargin_R_USP_F6,
			width:           16,
			maxWidth:        16,
			activeLanes:     func(l uint32) bool { return l == 15 },
			wantReversed:    false,
			wantProbedLane:  proto.Uint32(15),
			wantProbed:      false,
			wantMsgSubstr:   "LMR command failed",
			wantNoMsgSubstr: "Lane reversal",
		},
		{
			name:            "reserved maxWidth skips top-lane probe",
			rec:             lmtpb.LinkMargin_R_USP_F6,
			width:           4,
			maxWidth:        6,
			activeLanes:     func(l uint32) bool { return l >= 2 && l <= 5 },
			wantReversed:    false,
			wantProbedLane:  proto.Uint32(5),
			wantProbed:      false,
			wantMsgSubstr:   "LMR command failed",
			wantNoMsgSubstr: "Lane reversal",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeLMR(nil)
			if tc.indErrorSampler {
				f.caps[RptControlCapabilities] |= MskIndErrorSampler
			}
			f.fail = func(lane uint32, _ uint16) bool { return !tc.activeLanes(lane) }
			f.install(t)

			p := &port{width: tc.width, maxWidth: tc.maxWidth, lmrAddr: fakeLMRAddr}
			lt := &linktest{
				usp: p,
				dsp: p,
				pb:  &lmtpb.LinkMargin{},
				wg:  new(sync.WaitGroup),
			}

			rx := createReceiver(lt, tc.rec, 0)
			if rx == nil {
				t.Fatalf("createReceiver(%s) = nil, want receiver", tc.rec)
			}
			if rx.parallel != tc.wantParallel {
				t.Errorf("rx.parallel = %t, want %t", rx.parallel, tc.wantParallel)
			}
			if len(rx.lanes) != int(tc.width) {
				t.Fatalf("len(rx.lanes) = %d, want %d", len(rx.lanes), tc.width)
			}
			for i, ln := range rx.lanes {
				if ln.laneNumber != uint32(i) {
					t.Errorf("lanes[%d].laneNumber = %d, want %d", i, ln.laneNumber, i)
				}
				wantRegLane := i
				if tc.wantReversed {
					wantRegLane = int(tc.maxWidth) - 1 - i
				}
				wantAddr := lmrLaneAddr(fakeLMRAddr, wantRegLane)
				if ln.addr != wantAddr {
					t.Errorf("lanes[%d].addr = %#x, want %#x (reg lane %d)", i, ln.addr, wantAddr, wantRegLane)
				}
				if !ln.hasLMRLaneIndex || ln.lmrLaneIndex != uint32(wantRegLane) {
					t.Errorf("lanes[%d] LMR index = (%d, %t), want (%d, true)", i, ln.lmrLaneIndex, ln.hasLMRLaneIndex, wantRegLane)
				}
				ln.lane = &lmtpb.LinkMargin_Lane{}
				gotIdx := ln.GatherResult().LmrLaneIndex
				if tc.wantReversed && wantRegLane != i {
					if gotIdx == nil || *gotIdx != uint32(wantRegLane) {
						t.Errorf("lanes[%d].GatherResult().LmrLaneIndex = %v, want %d", i, gotIdx, wantRegLane)
					}
				} else if gotIdx != nil {
					t.Errorf("lanes[%d].GatherResult().LmrLaneIndex = %d, want nil", i, *gotIdx)
				}
			}
			if tc.wantProbedLane != nil {
				probed := len(f.laneTrace(*tc.wantProbedLane)) > 0
				if probed != tc.wantProbed {
					t.Errorf("lane %d probed = %t, want %t", *tc.wantProbedLane, probed, tc.wantProbed)
				}
			}
			msg := lt.pb.GetMessage()
			if tc.wantMsgSubstr == "" && msg != "" {
				t.Errorf("lt.pb.Message = %q, want empty", msg)
			}
			if tc.wantMsgSubstr != "" && !strings.Contains(msg, tc.wantMsgSubstr) {
				t.Errorf("lt.pb.Message = %q, want substring %q", msg, tc.wantMsgSubstr)
			}
			if tc.wantNoMsgSubstr != "" && strings.Contains(msg, tc.wantNoMsgSubstr) {
				t.Errorf("lt.pb.Message = %q, want no substring %q", msg, tc.wantNoMsgSubstr)
			}
		})
	}
}

func TestCreateReceiverLaneReversalGuards(t *testing.T) {
	t.Run("missing lmrAddr performs no config writes", func(t *testing.T) {
		origRead, origWrite := readWord, writeWord
		t.Cleanup(func() { readWord, writeWord = origRead, origWrite })
		writes := 0
		writeWord = func(_ pci.Dev, addr int32, val uint16) {
			writes++
			t.Errorf("unexpected writeWord(addr=%#x, val=%#x) when lmrAddr=0", addr, val)
		}
		readWord = func(_ pci.Dev, addr int32) uint16 {
			// buildMarginHooks may read Vendor/Device ID for optional port hooks.
			if addr != pci.RegVendorID && addr != pci.RegDeviceID {
				t.Errorf("unexpected readWord(addr=%#x) when lmrAddr=0", addr)
			}
			return 0
		}
		p := &port{width: 8, maxWidth: 16, lmrAddr: 0}
		lt := &linktest{usp: p, dsp: p, pb: &lmtpb.LinkMargin{}, wg: new(sync.WaitGroup)}
		rx := createReceiver(lt, lmtpb.LinkMargin_R_USP_F6, 0)
		if rx == nil {
			t.Fatal("createReceiver() = nil, want receiver")
		}
		if writes != 0 {
			t.Fatalf("writes = %d, want 0", writes)
		}
		if rx.parallel {
			t.Errorf("rx.parallel = true, want false")
		}
	})

	t.Run("topLane beyond extended config space skips probe", func(t *testing.T) {
		origRead, origWrite := readWord, writeWord
		t.Cleanup(func() { readWord, writeWord = origRead, origWrite })
		lmrAddr := int32(pci.ExtConfigSpaceSize - 0x20) // lane 0 fits, lane 15 overflows 0x1000
		topAddr := lmrLaneAddr(lmrAddr, 15)
		writeWord = func(_ pci.Dev, addr int32, _ uint16) {
			if addr >= topAddr {
				t.Errorf("unexpected probe write at addr=%#x (>= topAddr=%#x)", addr, topAddr)
			}
		}
		readWord = func(_ pci.Dev, _ int32) uint16 { return 0 }
		p := &port{width: 8, maxWidth: 16, lmrAddr: lmrAddr}
		lt := &linktest{usp: p, dsp: p, pb: &lmtpb.LinkMargin{}, wg: new(sync.WaitGroup)}
		rx := createReceiver(lt, lmtpb.LinkMargin_R_USP_F6, 0)
		if strings.Contains(lt.pb.GetMessage(), "Lane reversal") {
			t.Errorf("unexpected lane reversal message: %q", lt.pb.GetMessage())
		}
		if rx.lanes[0].addr != lmrLaneAddr(lmrAddr, 0) {
			t.Errorf("lanes[0].addr = %#x, want %#x", rx.lanes[0].addr, lmrLaneAddr(lmrAddr, 0))
		}
	})

	t.Run("trailing NoCmd on slot 0 skips reversal probe", func(t *testing.T) {
		origRead, origWrite := readWord, writeWord
		t.Cleanup(func() { readWord, writeWord = origRead, origWrite })
		const lmrAddr int32 = 0x100
		lane0Addr := lmrLaneAddr(lmrAddr, 0)
		topAddr := lmrLaneAddr(lmrAddr, 15)
		sawReport := false
		var last uint16
		writeWord = func(_ pci.Dev, addr int32, val uint16) {
			if addr == topAddr {
				t.Errorf("unexpected probe of topLane (addr=%#x) after slot 0 answered ReportCtrlCap", addr)
			}
			if addr == lane0Addr {
				last = val
				if val>>3&0x7 == MarginTypeReport {
					sawReport = true
				}
			}
		}
		readWord = func(_ pci.Dev, addr int32) uint16 {
			if addr != lane0Addr+2 {
				return 0
			}
			if last>>3&0x7 == MarginTypeReport {
				return MskIndErrorSampler<<8 | last&0xff
			}
			if sawReport && last>>3&0x7 == MarginTypeNoCmd {
				return 0 // Fail only the trailing NoCmd reflection.
			}
			return last
		}
		p := &port{width: 8, maxWidth: 16, lmrAddr: lmrAddr}
		lt := &linktest{usp: p, dsp: p, pb: &lmtpb.LinkMargin{}, wg: new(sync.WaitGroup)}
		rx := createReceiver(lt, lmtpb.LinkMargin_R_USP_F6, 0)
		if !rx.parallel {
			t.Errorf("rx.parallel = false, want true (capability from slot 0 preserved)")
		}
		if rx.lanes[0].addr != lane0Addr {
			t.Errorf("lanes[0].addr = %#x, want %#x (unreversed)", rx.lanes[0].addr, lane0Addr)
		}
		if strings.Contains(lt.pb.GetMessage(), "Lane reversal") {
			t.Errorf("unexpected lane reversal message: %q", lt.pb.GetMessage())
		}
		if !strings.Contains(lt.pb.GetMessage(), errTrailingNoCmd.Error()) {
			t.Errorf("message = %q, want substring %q", lt.pb.GetMessage(), errTrailingNoCmd.Error())
		}
	})
}

func TestOutputLaneError(t *testing.T) {
	testCases := []struct {
		name       string
		hwinfo     string
		laneNumber uint32
		err        error
		wantMsg    string
	}{
		{
			name:       "lane 0",
			hwinfo:     "BDF=0000:16:01.0;RX=USP_F6",
			laneNumber: 0,
			err:        errors.New("LMR command failed"),
			wantMsg:    "Lane 0 failed early: LMR command failed",
		},
		{
			name:       "wrapped error",
			hwinfo:     "BDF=0000:16:01.0;RX=RTD_C3",
			laneNumber: 15,
			err:        fmt.Errorf("setupAspect: %w", errors.New("no dwell time")),
			wantMsg:    "Lane 15 failed early: setupAspect: no dwell time",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			f, err := os.CreateTemp(t.TempDir(), "ocp_pipe")
			if err != nil {
				t.Fatalf("os.CreateTemp() failed: %v", err)
			}
			defer f.Close()
			origPipe := ocpPipe
			ocpPipe = f
			t.Cleanup(func() { ocpPipe = origPipe })
			r := &receiver{hwinfo: tc.hwinfo}

			r.outputLaneError(&Lane{laneNumber: tc.laneNumber}, tc.err)

			data, err := os.ReadFile(f.Name())
			if err != nil {
				t.Fatalf("os.ReadFile(%q) failed: %v", f.Name(), err)
			}
			got := &ocppb.OutputArtifact{}
			if err := protojson.Unmarshal(bytes.TrimSpace(data), got); err != nil {
				t.Fatalf("protojson.Unmarshal(%q) failed: %v", data, err)
			}
			// The sequence number and timestamp vary between runs.
			got.SequenceNumber = 0
			got.Timestamp = nil
			want := &ocppb.OutputArtifact{
				Artifact: &ocppb.OutputArtifact_TestStepArtifact{
					TestStepArtifact: &ocppb.TestStepArtifact{
						Artifact: &ocppb.TestStepArtifact_Error{
							Error: &ocppb.Error{
								Symptom: "pcie-lane-execution-error",
								Message: tc.wantMsg,
							},
						},
						TestStepId: tc.hwinfo,
					},
				},
			}
			if !proto.Equal(got, want) {
				t.Errorf("outputLaneError(lane %d, %v) wrote %v, want %v", tc.laneNumber, tc.err, got, want)
			}
		})
	}
}

func TestDiagnoseLanes(t *testing.T) {
	spec := &lmtpb.LinkMargin_TestSpec{}
	const hwinfo = "BDF=0000:01:00.0;RX=USP_F6"
	diag := func(typ ocppb.Diagnosis_Type, verdict, msg string) *ocppb.Diagnosis {
		return &ocppb.Diagnosis{
			Type:           typ,
			Verdict:        verdict,
			Message:        msg,
			HardwareInfoId: hwinfo,
		}
	}
	testCases := []struct {
		name      string
		lanes     []*Lane
		linkcheck bool
		gen       uint32
		width     uint32
		wantLanes int
		wantDiag  *ocppb.Diagnosis
	}{
		{
			name: "all tested lanes failed early",
			lanes: []*Lane{
				{laneNumber: 0, Tspec: spec, Pass: false, lane: nil},
				{laneNumber: 1, Tspec: spec, Pass: false, lane: nil},
			},
			linkcheck: true,
			gen:       5,
			width:     16,
			wantLanes: 0,
			wantDiag:  nil,
		},
		{
			name: "one lane failed early and one lane passed",
			lanes: []*Lane{
				{laneNumber: 0, Tspec: spec, Pass: false, lane: nil},
				{laneNumber: 1, Tspec: spec, Pass: true, lane: &lmtpb.LinkMargin_Lane{}},
			},
			linkcheck: true,
			gen:       5,
			width:     16,
			wantLanes: 1,
			wantDiag:  diag(ocppb.Diagnosis_PASS, "pcie_lmt-rx_ln-pass", "1 Rx-lane tested. All passed."),
		},
		{
			name: "one lane failed early and one lane failed margin",
			lanes: []*Lane{
				{laneNumber: 0, Tspec: spec, Pass: false, lane: nil},
				{laneNumber: 1, Tspec: spec, Pass: false, lane: &lmtpb.LinkMargin_Lane{}},
			},
			linkcheck: true,
			gen:       5,
			width:     16,
			wantLanes: 1,
			wantDiag:  diag(ocppb.Diagnosis_FAIL, "pcie_lmt-rx_ln-fail", "1 Rx-lane tested; 1 failed."),
		},
		{
			// A lane that aborts before any margin point (e.g. in readLaneParameters) keeps
			// the Pass=true default from Init, and must not be counted as a tested lane.
			name: "lane aborted before margining keeps Init default Pass",
			lanes: []*Lane{
				{laneNumber: 0, Tspec: spec, Pass: true, lane: nil},
				{laneNumber: 1, Tspec: spec, Pass: false, lane: &lmtpb.LinkMargin_Lane{}},
			},
			linkcheck: true,
			gen:       5,
			width:     16,
			wantLanes: 1,
			wantDiag:  diag(ocppb.Diagnosis_FAIL, "pcie_lmt-rx_ln-fail", "1 Rx-lane tested; 1 failed."),
		},
		{
			name: "no lanes specified",
			lanes: []*Lane{
				{laneNumber: 0, Pass: true},
				{laneNumber: 1, Pass: true},
			},
			linkcheck: true,
			gen:       5,
			width:     16,
			wantLanes: 0,
			wantDiag:  diag(ocppb.Diagnosis_UNKNOWN, "pcie_lmt-rx_ln-unknown", "0 Rx-lane tested."),
		},
		{
			name: "link width or speed changed",
			lanes: []*Lane{
				{laneNumber: 0, Tspec: spec, Pass: false, lane: nil},
			},
			linkcheck: false,
			gen:       4,
			width:     8,
			wantLanes: 0,
			wantDiag:  diag(ocppb.Diagnosis_FAIL, "pcie_lmt-rx_ln-fail", "Link width/speed changed from gen5x16 to gen4x8."),
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ocp := captureOCP(t)
			r := &receiver{
				hwinfo: hwinfo,
				port:   &port{gen: 5, width: 16},
				lanes:  tc.lanes,
			}

			gotLanes := r.diagnoseLanes(tc.linkcheck, tc.gen, tc.width)

			if len(gotLanes) != tc.wantLanes {
				t.Errorf("diagnoseLanes() gathered %d lanes, want %d", len(gotLanes), tc.wantLanes)
			}
			trimmed := strings.TrimSpace(ocp())
			if tc.wantDiag == nil {
				if trimmed != "" {
					t.Fatalf("diagnoseLanes() wrote %q, want no artifact", trimmed)
				}
				return
			}
			if trimmed == "" {
				t.Fatalf("diagnoseLanes() wrote no artifact, want %v", tc.wantDiag)
			}
			got := &ocppb.OutputArtifact{}
			if err := protojson.Unmarshal([]byte(trimmed), got); err != nil {
				t.Fatalf("protojson.Unmarshal(%q) failed: %v", trimmed, err)
			}
			got.SequenceNumber = 0
			got.Timestamp = nil
			want := &ocppb.OutputArtifact{
				Artifact: &ocppb.OutputArtifact_TestStepArtifact{
					TestStepArtifact: &ocppb.TestStepArtifact{
						Artifact:   &ocppb.TestStepArtifact_Diagnosis{Diagnosis: tc.wantDiag},
						TestStepId: hwinfo,
					},
				},
			}
			if !proto.Equal(got, want) {
				t.Errorf("diagnoseLanes() wrote %v, want %v", got, want)
			}
		})
	}
}

func TestGatherResultLmrLaneIndex(t *testing.T) {
	testCases := []struct {
		name           string
		init           bool
		lmrAddr        int32
		laneNumber     int
		remap          bool
		remapLane      int
		staleLmrIndex  *uint32
		wantLaneNumber uint32
		wantLmrIndex   *uint32
	}{
		{
			name:           "normal lane 0",
			init:           true,
			lmrAddr:        pci.ExtCapStart,
			laneNumber:     0,
			wantLaneNumber: 0,
		},
		{
			name:           "normal non-zero lane",
			init:           true,
			lmrAddr:        pci.ExtCapStart,
			laneNumber:     3,
			wantLaneNumber: 3,
		},
		{
			name:           "remapped lane",
			init:           true,
			lmrAddr:        pci.ExtCapStart,
			laneNumber:     0,
			remap:          true,
			remapLane:      15,
			wantLaneNumber: 0,
			wantLmrIndex:   proto.Uint32(15),
		},
		{
			name:           "remapped lane to 0",
			init:           true,
			lmrAddr:        pci.ExtCapStart,
			laneNumber:     7,
			remap:          true,
			remapLane:      0,
			wantLaneNumber: 7,
			wantLmrIndex:   proto.Uint32(0),
		},
		{
			name:           "last fitting slot in extended config space",
			init:           true,
			lmrAddr:        pci.ExtConfigSpaceSize - 12,
			laneNumber:     1,
			remap:          true,
			remapLane:      0,
			wantLaneNumber: 1,
			wantLmrIndex:   proto.Uint32(0),
		},
		{
			name:           "missing LMR",
			init:           true,
			lmrAddr:        0,
			laneNumber:     0,
			remap:          true,
			remapLane:      15,
			wantLaneNumber: 0,
		},
		{
			name:           "just below ExtCapStart",
			init:           true,
			lmrAddr:        pci.ExtCapStart - 4,
			laneNumber:     0,
			remap:          true,
			remapLane:      15,
			wantLaneNumber: 0,
		},
		{
			name:           "register exceeding ExtConfigSpaceSize",
			init:           true,
			lmrAddr:        pci.ExtConfigSpaceSize - 12,
			laneNumber:     0,
			remap:          true,
			remapLane:      1,
			wantLaneNumber: 0,
		},
		{
			name:           "uninitialized lane",
			laneNumber:     2,
			wantLaneNumber: 2,
		},
		{
			name:           "reused proto clears stale LmrLaneIndex",
			init:           true,
			lmrAddr:        pci.ExtCapStart,
			laneNumber:     0,
			staleLmrIndex:  proto.Uint32(15),
			wantLaneNumber: 0,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ln := &Lane{laneNumber: uint32(tc.laneNumber), lane: &lmtpb.LinkMargin_Lane{}}
			if tc.init {
				ln.Init(&lmtpb.LinkMargin{}, pci.Dev{}, tc.laneNumber, tc.lmrAddr,
					lmtpb.LinkMargin_R_DSP_A1, 16e9, nil, nil, &receiver{})
				if tc.remap {
					ln.setLMRLane(tc.lmrAddr, tc.remapLane)
				}
				ln.lane = &lmtpb.LinkMargin_Lane{LmrLaneIndex: tc.staleLmrIndex}
			}
			got := ln.GatherResult()
			if got == nil {
				t.Fatalf("GatherResult() = nil, want non-nil")
			}
			if got.LaneNumber != tc.wantLaneNumber {
				t.Errorf("GatherResult().LaneNumber = %d, want %d", got.LaneNumber, tc.wantLaneNumber)
			}
			if tc.wantLmrIndex == nil {
				if got.LmrLaneIndex != nil {
					t.Errorf("GatherResult().LmrLaneIndex = %d, want nil", *got.LmrLaneIndex)
				}
				return
			}
			if got.LmrLaneIndex == nil {
				t.Fatalf("GatherResult().LmrLaneIndex = nil, want %d", *tc.wantLmrIndex)
			}
			if *got.LmrLaneIndex != *tc.wantLmrIndex {
				t.Errorf("GatherResult().LmrLaneIndex = %d, want %d", *got.LmrLaneIndex, *tc.wantLmrIndex)
			}
		})
	}
	t.Run("out-of-range remap clears previous valid slot", func(t *testing.T) {
		ln := &Lane{}
		ln.Init(&lmtpb.LinkMargin{}, pci.Dev{}, 0, pci.ExtCapStart,
			lmtpb.LinkMargin_R_DSP_A1, 16e9, nil, nil, &receiver{})
		ln.setLMRLane(pci.ExtCapStart, 15)
		ln.lane = &lmtpb.LinkMargin_Lane{}
		if got := ln.GatherResult().LmrLaneIndex; got == nil || *got != 15 {
			t.Fatalf("before invalid remap: GatherResult().LmrLaneIndex = %v, want 15", got)
		}
		ln.setLMRLane(pci.ExtConfigSpaceSize-12, 1)
		ln.lane = &lmtpb.LinkMargin_Lane{}
		if got := ln.GatherResult().LmrLaneIndex; got != nil {
			t.Errorf("after invalid remap: GatherResult().LmrLaneIndex = %d, want nil", *got)
		}
	})
}

func TestMarginLinksBoundedExp(t *testing.T) {
	testCases := []struct {
		name     string
		aspect   lmtpb.LinkMargin_MarginAspectEnum
		mode     lmtpb.LinkMargin_TestSpec_SearchMode
		wantFail bool
	}{
		{"M_TIMING bounded_exp fail-closed", lmtpb.LinkMargin_M_TIMING, lmtpb.LinkMargin_TestSpec_SEARCH_MODE_BOUNDED_EXP, true},
		{"M_VOLTAGE bounded_exp fail-closed", lmtpb.LinkMargin_M_VOLTAGE, lmtpb.LinkMargin_TestSpec_SEARCH_MODE_BOUNDED_EXP, true},
		{"M_TIMING linear succeeds", lmtpb.LinkMargin_M_TIMING, lmtpb.LinkMargin_TestSpec_SEARCH_MODE_LINEAR, false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeLMR(map[uint32]laneEye{0: {tPos: upTo(1), tNeg: upTo(1)}, 1: {tPos: upTo(1), tNeg: upTo(1)}})
			f.install(t)
			fakeRead, fakeWrite := readWord, writeWord
			readWord = func(dev pci.Dev, addr int32) uint16 {
				if addr == fakeLMRAddr+pci.LMRPortSta {
					return pci.LMRPortStaReady
				}
				if addr == pci.ExpLnkSta {
					return 2<<LinkStatusWidthPos | Speed16G
				}
				if addr < pci.ExtCapStart {
					return 0
				}
				return fakeRead(dev, addr)
			}
			writeWord = func(dev pci.Dev, addr int32, val uint16) {
				if addr < pci.ExtCapStart {
					return
				}
				fakeWrite(dev, addr, val)
			}
			ocp := captureOCP(t)
			origStart, origEnd, origLts := testRunStart, testRunEnd, lts
			origScan, origValid, origGetLinks := pciScanDevices, pciDevValid, getLinks
			t.Cleanup(func() {
				testRunStart, testRunEnd, lts = origStart, origEnd, origLts
				pciScanDevices, pciDevValid, getLinks = origScan, origValid, origGetLinks
			})

			cfg := &lmtpb.LinkMargin{
				LinkTarget: &lmtpb.PcieLinkTarget{AllLinks: proto.Bool(true)},
				TestSpecs: []*lmtpb.LinkMargin_TestSpec{{
					Receiver:    lmtpb.LinkMargin_R_DSP_A1.Enum(),
					Aspect:      tc.aspect.Enum(),
					StartOffset: proto.Uint32(1),
					Step:        proto.Uint32(1),
					ErrorLimit:  4,
					SearchMode:  tc.mode.Enum(),
				}},
			}
			lt := &linktest{
				usp:       &port{width: 2, gen: Speed16G, lmrAddr: fakeLMRAddr, speed: 16e9},
				dsp:       &port{width: 2, gen: Speed16G, lmrAddr: fakeLMRAddr, speed: 16e9},
				pb:        proto.Clone(cfg).(*lmtpb.LinkMargin),
				testReady: true,
				wg:        new(sync.WaitGroup),
			}
			OcpInit(ocpPipe, "pcie_lmt", "test", "lmt", cfg)
			pciScanDevices = func() pci.Dev { return pci.Dev{} }
			pciDevValid = func(pci.Dev) bool { return true }
			getLinks = func(pci.Dev, *lmtpb.LinkMargin) ([]*linktest, error) { return []*linktest{lt}, nil }

			err := MarginLinks(cfg)
			if closeErr := ocpPipe.Close(); !errors.Is(closeErr, os.ErrClosed) {
				t.Errorf("ocpPipe.Close() after MarginLinks() = %v, want os.ErrClosed", closeErr)
			}
			var gotErr *ocppb.Error
			var gotEnd *ocppb.TestRunEnd
			sawStepStart := false
			for line := range strings.SplitSeq(strings.TrimSpace(ocp()), "\n") {
				arti := &ocppb.OutputArtifact{}
				if uErr := protojson.Unmarshal([]byte(line), arti); uErr != nil {
					t.Fatalf("protojson.Unmarshal(%q) failed: %v", line, uErr)
				}
				sawStepStart = sawStepStart || arti.GetTestStepArtifact().GetTestStepStart() != nil
				if e := arti.GetTestRunArtifact().GetError(); e != nil {
					gotErr = e
				}
				if end := arti.GetTestRunArtifact().GetTestRunEnd(); end != nil {
					gotEnd = end
				}
			}
			if !tc.wantFail {
				if err != nil {
					t.Fatalf("MarginLinks() = %v, want nil", err)
				}
				if len(lt.pb.GetReceiverLanes()) != 2 || !sawStepStart || gotErr != nil {
					t.Errorf("linear MarginLinks() = (lanes=%d, stepStart=%t, err=%v), want (2, true, nil)", len(lt.pb.GetReceiverLanes()), sawStepStart, gotErr)
				}
				if gotEnd.GetStatus() != ocppb.TestRunEnd_COMPLETE || gotEnd.GetResult() != ocppb.TestRunEnd_PASS {
					t.Errorf("OCP TestRunEnd = %v, want (COMPLETE, PASS)", gotEnd)
				}
				return
			}
			const wantMsg = "SEARCH_MODE_BOUNDED_EXP requires independent error sampler"
			if err == nil || !strings.Contains(err.Error(), wantMsg) {
				t.Fatalf("MarginLinks() = %v, want error containing %q", err, wantMsg)
			}
			if !strings.Contains(lt.pb.GetMessage(), wantMsg) || len(lt.pb.GetReceiverLanes()) != 0 {
				t.Errorf("link pb = (message=%q, lanes=%d), want diagnostic message and 0 lanes", lt.pb.GetMessage(), len(lt.pb.GetReceiverLanes()))
			}
			if trace := f.globalTrace(); len(trace) == 0 || slices.ContainsFunc(trace, func(cmd string) bool { return cmd != "L0:Report:0x88" }) {
				t.Errorf("unexpected trace before fail-closed abort: %v", trace)
			}
			if sawStepStart || gotErr.GetSymptom() != "pcie-bounded-exp-unsupported" {
				t.Errorf("OCP artifacts = (stepStart=%t, err=%v), want (false, pcie-bounded-exp-unsupported)", sawStepStart, gotErr)
			}
			if gotEnd.GetStatus() != ocppb.TestRunEnd_ERROR || gotEnd.GetResult() != ocppb.TestRunEnd_NOT_APPLICABLE {
				t.Errorf("OCP TestRunEnd = %v, want (ERROR, NOT_APPLICABLE)", gotEnd)
			}
		})
	}
}

func TestCreateReceiverSkipsUnreadyPort(t *testing.T) {
	if (*port)(nil).isLMRReady() {
		t.Error("(*port)(nil).isLMRReady() = true, want false")
	}
	testCases := []struct {
		name string
		port *port
	}{
		{
			name: "missing LMR capability (lmrAddr=0)",
			port: &port{width: 8, lmrAddr: 0},
		},
		{
			name: "lmrAddr below ExtCapStart",
			port: &port{width: 8, lmrAddr: pci.ExtCapStart - 4},
		},
		{
			name: "port marked unready despite valid lmrAddr",
			port: &port{width: 8, lmrAddr: fakeLMRAddr, notReadyReason: "Margining Ready is Clear"},
		},
		{
			name: "zero width",
			port: &port{width: 0, lmrAddr: fakeLMRAddr},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			origRead, origWrite := readWord, writeWord
			t.Cleanup(func() { readWord, writeWord = origRead, origWrite })
			writes := 0
			writeWord = func(_ pci.Dev, addr int32, val uint16) {
				writes++
				t.Errorf("unexpected writeWord(addr=%#x, val=%#x)", addr, val)
			}
			readWord = func(_ pci.Dev, addr int32) uint16 {
				if addr != pci.RegVendorID && addr != pci.RegDeviceID {
					t.Errorf("unexpected readWord(addr=%#x)", addr)
				}
				return 0
			}
			lt := &linktest{
				usp: tc.port,
				dsp: tc.port,
				pb:  &lmtpb.LinkMargin{},
				wg:  new(sync.WaitGroup),
			}
			rx := createReceiver(lt, lmtpb.LinkMargin_R_USP_F6, 0)
			if rx == nil {
				t.Fatal("createReceiver() = nil, want non-nil receiver")
			}
			if writes != 0 {
				t.Errorf("writes = %d, want 0", writes)
			}
			if len(rx.lanes) != 0 {
				t.Errorf("len(rx.lanes) = %d, want 0", len(rx.lanes))
			}
			if rx.parallel {
				t.Errorf("rx.parallel = true, want false")
			}
		})
	}
}

func TestMarginLinkSkipsPortWithoutLMR(t *testing.T) {
	const pcieCapOffset int32 = 0x70
	f := newFakeLMR(map[uint32]laneEye{
		0: {
			tPos: func(s uint16) bool { return s <= 2 },
			tNeg: func(s uint16) bool { return s <= 2 },
		},
	})
	ocp := captureOCP(t)
	origRead, origWrite := readWord, writeWord
	t.Cleanup(func() { readWord, writeWord = origRead, origWrite })

	lnkSta := uint16(1<<LinkStatusWidthPos | Speed16G)
	writeWord = func(dev pci.Dev, addr int32, val uint16) {
		if addr < pci.ExtCapStart {
			if addr != pcieCapOffset+pci.ExpLnkCtl && addr != pcieCapOffset+pci.ExpLnkCtl2 {
				t.Errorf("unexpected standard config write at addr=%#x val=%#x", addr, val)
			}
			return
		}
		f.write(dev, addr, val)
	}
	readWord = func(dev pci.Dev, addr int32) uint16 {
		switch addr {
		case pci.RegVendorID, pci.RegDeviceID, pcieCapOffset + pci.ExpLnkCtl, pcieCapOffset + pci.ExpLnkCtl2:
			return 0
		case pcieCapOffset + pci.ExpLnkSta2:
			return pci.ExpLnkSta2Retimer // Retimer present, but untargeted; must not be created.
		case pcieCapOffset + pci.ExpLnkSta:
			return lnkSta
		case fakeLMRAddr + pci.LMRPortSta:
			return pci.LMRPortStaReady
		default:
			if addr < pci.ExtCapStart {
				t.Errorf("unexpected standard config read at addr=%#x", addr)
				return 0
			}
			return f.read(dev, addr)
		}
	}

	lt := &linktest{
		dsp: &port{width: 1, gen: Speed16G, speed: 16e9, pcieCapOffset: pcieCapOffset, lmrAddr: fakeLMRAddr, testReady: true},
		usp: &port{isUSP: true, width: 1, gen: Speed16G, speed: 16e9, pcieCapOffset: pcieCapOffset, lmrAddr: 0, testReady: false},
		pb: &lmtpb.LinkMargin{
			TestSpecs: []*lmtpb.LinkMargin_TestSpec{
				{
					Receiver:     lmtpb.LinkMargin_R_USP_F6.Enum(),
					Aspect:       lmtpb.LinkMargin_M_TIMING.Enum(),
					TargetOffset: proto.Uint32(1),
					ErrorLimit:   4,
					Samples:      1,
				},
				{
					Receiver:     lmtpb.LinkMargin_R_USP_F6.Enum(),
					Aspect:       lmtpb.LinkMargin_M_VOLTAGE.Enum(),
					TargetOffset: proto.Uint32(1),
					ErrorLimit:   4,
					Samples:      1,
				},
				{
					Receiver:     lmtpb.LinkMargin_R_DSP_A1.Enum(),
					Aspect:       lmtpb.LinkMargin_M_TIMING.Enum(),
					TargetOffset: proto.Uint32(1),
					ErrorLimit:   4,
					Samples:      1,
				},
				{
					Receiver: lmtpb.LinkMargin_R_DSP_A1.Enum(), // Missing aspect; ignored without dropping valid spec.
				},
				{
					Receiver: lmtpb.LinkMargin_R_BROADCAST0.Enum(),
					Aspect:   lmtpb.LinkMargin_M_TIMING.Enum(),
				},
				{
					Receiver: lmtpb.LinkMargin_R_RESERVED.Enum(),
					Aspect:   lmtpb.LinkMargin_M_TIMING.Enum(),
				},
			},
		},
		wg: new(sync.WaitGroup),
	}

	if err := lt.marginLink(); err != nil {
		t.Fatalf("marginLink() = %v, want nil", err)
	}

	if got := strings.Count(lt.pb.GetMessage(), "Skipping receiver"); got != 1 {
		t.Errorf("Skipping receiver count in message = %d, want 1; msg=%q", got, lt.pb.GetMessage())
	}
	const wantDefaultReason = "port lacks LMR capability (lmrAddr=0x0)"
	if !strings.Contains(lt.pb.GetMessage(), wantDefaultReason) {
		t.Errorf("message = %q, want substring %q", lt.pb.GetMessage(), wantDefaultReason)
	}
	if len(lt.pb.GetReceiverLanes()) != 1 || lt.pb.GetReceiverLanes()[0].GetReceiver() != lmtpb.LinkMargin_R_DSP_A1 {
		t.Errorf("ReceiverLanes = %v, want 1 lane for R_DSP_A1", lt.pb.GetReceiverLanes())
	}
	uspHWInfo := lt.allRx[lmtpb.LinkMargin_R_USP_F6].hwinfo
	var lmrErrStepStartCount, lmrErrCount, lmrErrStepEndCount int
	for _, line := range strings.Split(strings.TrimSpace(ocp()), "\n") {
		if line == "" {
			continue
		}
		arti := &ocppb.OutputArtifact{}
		if err := protojson.Unmarshal([]byte(line), arti); err != nil {
			t.Fatalf("protojson.Unmarshal(%q) failed: %v", line, err)
		}
		step := arti.GetTestStepArtifact()
		if step.GetTestStepId() == uspHWInfo && step.GetTestStepStart().GetName() == "LMT@"+uspHWInfo {
			lmrErrStepStartCount++
		}
		if errPb := step.GetError(); errPb.GetSymptom() == "pcie-lmr-not-supported" && strings.Contains(errPb.GetMessage(), wantDefaultReason) {
			lmrErrCount++
		}
		if step.GetTestStepEnd().GetStatus() == ocppb.TestRunEnd_ERROR {
			lmrErrStepEndCount++
		}
	}
	if lmrErrStepStartCount != 1 {
		t.Errorf("skipped USP TestStepStart count = %d, want 1", lmrErrStepStartCount)
	}
	if lmrErrCount != 1 {
		t.Errorf("pcie-lmr-not-supported OCP error count = %d, want 1", lmrErrCount)
	}
	if lmrErrStepEndCount != 1 {
		t.Errorf("TestRunEnd_ERROR step end count = %d, want 1", lmrErrStepEndCount)
	}
	if lt.allRx[lmtpb.LinkMargin_R_RTU_B2] != nil {
		t.Errorf("untargeted present receiver R_RTU_B2 was created: %+v", lt.allRx[lmtpb.LinkMargin_R_RTU_B2])
	}
	if strings.Contains(lt.pb.GetMessage(), "Link width/speed changed") {
		t.Errorf("unexpected width/speed change in message: %q", lt.pb.GetMessage())
	}
}

func TestPrepAndRestoreLink(t *testing.T) {
	origRead, origWrite := readWord, writeWord
	t.Cleanup(func() { readWord, writeWord = origRead, origWrite })
	const dspCap, uspCap int32 = 0x40, 0x70
	regs := map[int32]uint16{
		dspCap + pci.ExpLnkCtl:  0x0008 | pci.ExpLnkCtlASPMMask,
		dspCap + pci.ExpLnkCtl2: 0x0004,
		dspCap + pci.ExpLnkSta:  1<<LinkStatusWidthPos | Speed16G,
		uspCap + pci.ExpLnkCtl:  0x0008 | pci.ExpLnkCtlHWAutWD | pci.ExpLnkCtlASPMMask,
		uspCap + pci.ExpLnkCtl2: 0x0004 | pci.ExpLnkCtl2SpeedDis,
		uspCap + pci.ExpLnkSta:  1<<LinkStatusWidthPos | Speed16G,
	}
	readWord = func(_ pci.Dev, addr int32) uint16 { return regs[addr] }
	writeWord = func(_ pci.Dev, addr int32, val uint16) { regs[addr] = val }

	lt := &linktest{
		dsp: &port{width: 1, maxWidth: 1, gen: Speed16G, speed: 16e9, pcieCapOffset: dspCap, lmrAddr: fakeLMRAddr, testReady: true},
		usp: &port{isUSP: true, width: 1, maxWidth: 1, gen: Speed16G, speed: 16e9, pcieCapOffset: uspCap, lmrAddr: fakeLMRAddr, testReady: true},
		pb:  &lmtpb.LinkMargin{},
	}
	lt.prepLink()
	if lt.dsp.hawd || lt.dsp.hasd || !lt.usp.hawd || !lt.usp.hasd {
		t.Fatalf("saved flags dsp=(%t,%t) usp=(%t,%t), want (false,false) (true,true)",
			lt.dsp.hawd, lt.dsp.hasd, lt.usp.hawd, lt.usp.hasd)
	}
	for _, want := range []struct {
		addr int32
		val  uint16
	}{
		{dspCap + pci.ExpLnkCtl, 0x0008 | pci.ExpLnkCtlHWAutWD},
		{dspCap + pci.ExpLnkCtl2, 0x0004 | pci.ExpLnkCtl2SpeedDis},
		{uspCap + pci.ExpLnkCtl, 0x0008 | pci.ExpLnkCtlHWAutWD},
		{uspCap + pci.ExpLnkCtl2, 0x0004 | pci.ExpLnkCtl2SpeedDis},
	} {
		if regs[want.addr] != want.val {
			t.Errorf("after prepLink regs[%#x] = %#04x, want %#04x", want.addr, regs[want.addr], want.val)
		}
		regs[want.addr] |= 0x0010 // Ensure restoreLink reads-modifies-writes rather than overwriting.
	}
	lt.restoreLink()
	for _, want := range []struct {
		addr int32
		val  uint16
	}{
		{dspCap + pci.ExpLnkCtl, 0x0018},
		{dspCap + pci.ExpLnkCtl2, 0x0014},
		{uspCap + pci.ExpLnkCtl, 0x0018 | pci.ExpLnkCtlHWAutWD},
		{uspCap + pci.ExpLnkCtl2, 0x0014 | pci.ExpLnkCtl2SpeedDis},
	} {
		if regs[want.addr] != want.val {
			t.Errorf("after restoreLink regs[%#x] = %#04x, want %#04x", want.addr, regs[want.addr], want.val)
		}
	}
}
func TestTargetedReceivers(t *testing.T) {
	got := targetedReceivers([]*lmtpb.LinkMargin_TestSpec{
		{Receiver: lmtpb.LinkMargin_R_BROADCAST0.Enum(), Aspect: lmtpb.LinkMargin_M_TIMING.Enum()},
		{Receiver: lmtpb.LinkMargin_R_RESERVED.Enum(), Aspect: lmtpb.LinkMargin_M_VOLTAGE.Enum()},
		{Receiver: lmtpb.LinkMargin_R_RTU_B2.Enum()}, // Missing aspect.
		{Receiver: lmtpb.LinkMargin_R_DSP_A1.Enum(), Aspect: lmtpb.LinkMargin_M_TIMING.Enum()},
		{Receiver: lmtpb.LinkMargin_R_USP_F6.Enum(), Aspect: lmtpb.LinkMargin_M_VOLTAGE.Enum()},
	})
	var want [ReceiverEnumSize]bool
	want[lmtpb.LinkMargin_R_DSP_A1] = true
	want[lmtpb.LinkMargin_R_USP_F6] = true
	if got != want {
		t.Errorf("targetedReceivers() = %v, want %v", got, want)
	}
}

func TestSkipUnreadyReceiverCustomReason(t *testing.T) {
	ocp := captureOCP(t)
	lt := &linktest{pb: &lmtpb.LinkMargin{}}
	r := &receiver{
		rec:    lmtpb.LinkMargin_R_USP_F6,
		hwinfo: fakeHWInfo,
		port:   &port{notReadySymptom: "custom-symptom", notReadyReason: "custom reason"},
	}
	lt.skipUnreadyReceiver(r)
	if !strings.Contains(lt.pb.GetMessage(), "custom reason") || strings.Contains(lt.pb.GetMessage(), "port lacks LMR capability") {
		t.Errorf("message = %q, want custom reason without default fallback", lt.pb.GetMessage())
	}
	var gotErr bool
	for _, line := range strings.Split(strings.TrimSpace(ocp()), "\n") {
		arti := &ocppb.OutputArtifact{}
		if err := protojson.Unmarshal([]byte(line), arti); err != nil {
			t.Fatalf("protojson.Unmarshal(%q) failed: %v", line, err)
		}
		if errPb := arti.GetTestStepArtifact().GetError(); errPb.GetSymptom() == "custom-symptom" && strings.Contains(errPb.GetMessage(), "custom reason") {
			gotErr = true
		}
	}
	if !gotErr {
		t.Errorf("missing custom-symptom OCP error in %s", ocp())
	}
}

func TestWaitMarginingReady(t *testing.T) {
	origTimeout, origInterval := marginReadyTimeout, marginReadyPollInterval
	marginReadyTimeout = 5 * time.Millisecond
	marginReadyPollInterval = time.Millisecond
	t.Cleanup(func() {
		marginReadyTimeout = origTimeout
		marginReadyPollInterval = origInterval
	})

	testCases := []struct {
		name          string
		statusSeq     []uint16
		portCap       uint16
		wantReady     bool
		wantMsgSubstr string
		wantMaxReads  int
	}{
		{
			name:         "ready immediately",
			statusSeq:    []uint16{pci.LMRPortStaReady},
			wantReady:    true,
			wantMaxReads: 1,
		},
		{
			name:         "ready after brief poll",
			statusSeq:    []uint16{0, 0, pci.LMRPortStaReady},
			wantReady:    true,
			wantMaxReads: 3,
		},
		{
			name:          "stays clear until timeout",
			statusSeq:     []uint16{0},
			portCap:       0,
			wantReady:     false,
			wantMsgSubstr: "Margining Ready bit is Clear",
		},
		{
			name:          "driver software not ready",
			statusSeq:     []uint16{0},
			portCap:       pci.LMRPortCapDriverSW,
			wantReady:     false,
			wantMsgSubstr: "Margining Software Ready are Clear",
		},
		{
			name:          "config read 0xFFFF fails immediately",
			statusSeq:     []uint16{0xFFFF},
			wantReady:     false,
			wantMsgSubstr: "0xFFFF",
			wantMaxReads:  1,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.wantReady {
				marginReadyTimeout = time.Second
			} else {
				marginReadyTimeout = 5 * time.Millisecond
			}
			origRead := readWord
			t.Cleanup(func() { readWord = origRead })
			reads := 0
			readWord = func(_ pci.Dev, addr int32) uint16 {
				switch addr {
				case fakeLMRAddr + pci.LMRPortSta:
					idx := reads
					if idx >= len(tc.statusSeq) {
						idx = len(tc.statusSeq) - 1
					}
					reads++
					return tc.statusSeq[idx]
				case fakeLMRAddr + pci.LMRPortCap:
					return tc.portCap
				default:
					t.Errorf("unexpected readWord(addr=%#x)", addr)
					return 0
				}
			}

			p := &port{width: 4, lmrAddr: fakeLMRAddr, testReady: true}
			lt := &linktest{dsp: p, usp: p, pb: &lmtpb.LinkMargin{}}
			lt.waitMarginingReady(p)

			if got := p.isLMRReady(); got != tc.wantReady {
				t.Errorf("isLMRReady() = %t, want %t (reason=%q)", got, tc.wantReady, p.notReadyReason)
			}
			if tc.wantMaxReads > 0 && reads > tc.wantMaxReads {
				t.Errorf("status reads = %d, want <= %d", reads, tc.wantMaxReads)
			}
			if tc.wantMsgSubstr != "" && !strings.Contains(lt.pb.GetMessage(), tc.wantMsgSubstr) {
				t.Errorf("message = %q, want substring %q", lt.pb.GetMessage(), tc.wantMsgSubstr)
			}
			if !tc.wantReady && p.notReadySymptom != "pcie-lmr-not-ready" {
				t.Errorf("notReadySymptom = %q, want %q", p.notReadySymptom, "pcie-lmr-not-ready")
			}
		})
	}
}

func TestMarginLinkSkipsPortWhenMarginingNotReady(t *testing.T) {
	origTimeout, origInterval := marginReadyTimeout, marginReadyPollInterval
	marginReadyTimeout = 2 * time.Millisecond
	marginReadyPollInterval = time.Millisecond
	t.Cleanup(func() {
		marginReadyTimeout = origTimeout
		marginReadyPollInterval = origInterval
	})

	const pcieCapOffset int32 = 0x70
	const dspLMR int32 = 0x200
	f := newFakeLMR(map[uint32]laneEye{
		0: {
			tPos: func(s uint16) bool { return s <= 2 },
			tNeg: func(s uint16) bool { return s <= 2 },
		},
	})
	ocp := captureOCP(t)
	origRead, origWrite := readWord, writeWord
	t.Cleanup(func() { readWord, writeWord = origRead, origWrite })

	lnkSta := uint16(1<<LinkStatusWidthPos | Speed16G)
	writeWord = func(dev pci.Dev, addr int32, val uint16) {
		if addr >= dspLMR {
			t.Errorf("unexpected LMR write to unready DSP at addr=%#x val=%#x", addr, val)
			return
		}
		if addr < pci.ExtCapStart {
			return
		}
		f.write(dev, addr, val)
	}
	readWord = func(dev pci.Dev, addr int32) uint16 {
		switch addr {
		case pci.RegVendorID, pci.RegDeviceID, pcieCapOffset + pci.ExpLnkCtl, pcieCapOffset + pci.ExpLnkCtl2, pcieCapOffset + pci.ExpLnkSta2:
			return 0
		case pcieCapOffset + pci.ExpLnkSta:
			return lnkSta
		case dspLMR + pci.LMRPortSta, dspLMR + pci.LMRPortCap:
			return 0 // DSP Margining Ready is Clear.
		case fakeLMRAddr + pci.LMRPortSta:
			return pci.LMRPortStaReady // USP Margining Ready is Set.
		default:
			return f.read(dev, addr)
		}
	}

	lt := &linktest{
		dsp: &port{width: 1, gen: Speed16G, speed: 16e9, pcieCapOffset: pcieCapOffset, lmrAddr: dspLMR, testReady: true},
		usp: &port{isUSP: true, width: 1, gen: Speed16G, speed: 16e9, pcieCapOffset: pcieCapOffset, lmrAddr: fakeLMRAddr, testReady: true},
		pb: &lmtpb.LinkMargin{
			TestSpecs: []*lmtpb.LinkMargin_TestSpec{
				{
					Receiver:     lmtpb.LinkMargin_R_DSP_A1.Enum(),
					Aspect:       lmtpb.LinkMargin_M_TIMING.Enum(),
					TargetOffset: proto.Uint32(1),
					ErrorLimit:   4,
					Samples:      1,
				},
				{
					Receiver:     lmtpb.LinkMargin_R_USP_F6.Enum(),
					Aspect:       lmtpb.LinkMargin_M_TIMING.Enum(),
					TargetOffset: proto.Uint32(1),
					ErrorLimit:   4,
					Samples:      1,
				},
			},
		},
		wg: new(sync.WaitGroup),
	}

	if err := lt.marginLink(); err != nil {
		t.Fatalf("marginLink() = %v, want nil", err)
	}

	if len(lt.pb.GetReceiverLanes()) != 1 || lt.pb.GetReceiverLanes()[0].GetReceiver() != lmtpb.LinkMargin_R_USP_F6 {
		t.Errorf("ReceiverLanes = %v, want 1 lane for R_USP_F6", lt.pb.GetReceiverLanes())
	}
	var notReadyErrCount int
	for _, line := range strings.Split(strings.TrimSpace(ocp()), "\n") {
		if line == "" {
			continue
		}
		arti := &ocppb.OutputArtifact{}
		if err := protojson.Unmarshal([]byte(line), arti); err != nil {
			t.Fatalf("protojson.Unmarshal(%q) failed: %v", line, err)
		}
		if arti.GetTestStepArtifact().GetError().GetSymptom() == "pcie-lmr-not-ready" {
			notReadyErrCount++
		}
	}
	if notReadyErrCount != 1 {
		t.Errorf("pcie-lmr-not-ready OCP error count = %d, want 1", notReadyErrCount)
	}
}

func TestMarginLinkMarginingReadyTargeting(t *testing.T) {
	origTimeout, origInterval := marginReadyTimeout, marginReadyPollInterval
	marginReadyTimeout = 2 * time.Millisecond
	marginReadyPollInterval = time.Millisecond
	t.Cleanup(func() { marginReadyTimeout, marginReadyPollInterval = origTimeout, origInterval })

	const pcieCap, dspLMR, uspLMR int32 = 0x70, 0x200, 0x300
	testCases := []struct {
		name        string
		rec         lmtpb.LinkMargin_ReceiverEnum
		lnkSta2     uint16
		wantDSPRead bool
		wantUSPRead bool
	}{
		{"retimer0 absent skips DSP poll", lmtpb.LinkMargin_R_RTU_B2, 0, false, false},
		{"retimer0 present polls DSP", lmtpb.LinkMargin_R_RTU_B2, pci.ExpLnkSta2Retimer, true, false},
		{"retimer1 absent skips DSP poll", lmtpb.LinkMargin_R_RTU_D4, pci.ExpLnkSta2Retimer, false, false},
		{"retimer1 present polls DSP", lmtpb.LinkMargin_R_RTU_D4, pci.ExpLnkSta2TwoRetimers, true, false},
		{"unready USP polled and skipped", lmtpb.LinkMargin_R_USP_F6, 0, false, true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			captureOCP(t)
			origRead, origWrite := readWord, writeWord
			t.Cleanup(func() { readWord, writeWord = origRead, origWrite })
			var dspReads, uspReads int
			writeWord = func(_ pci.Dev, addr int32, val uint16) {
				if addr >= pci.ExtCapStart {
					t.Errorf("unexpected LMR write at addr=%#x val=%#x", addr, val)
				}
			}
			readWord = func(_ pci.Dev, addr int32) uint16 {
				switch addr {
				case pcieCap + pci.ExpLnkSta2:
					return tc.lnkSta2
				case pcieCap + pci.ExpLnkSta:
					return 1<<LinkStatusWidthPos | Speed16G
				case dspLMR + pci.LMRPortSta:
					dspReads++
				case uspLMR + pci.LMRPortSta:
					uspReads++
				}
				return 0 // Margining Ready Clear.
			}
			lt := &linktest{
				dsp: &port{width: 1, gen: Speed16G, speed: 16e9, pcieCapOffset: pcieCap, lmrAddr: dspLMR, testReady: true},
				usp: &port{isUSP: true, width: 1, gen: Speed16G, speed: 16e9, pcieCapOffset: pcieCap, lmrAddr: uspLMR, testReady: true},
				pb: &lmtpb.LinkMargin{
					TestSpecs: []*lmtpb.LinkMargin_TestSpec{{Receiver: tc.rec.Enum(), Aspect: lmtpb.LinkMargin_M_TIMING.Enum()}},
				},
				wg: new(sync.WaitGroup),
			}
			if err := lt.marginLink(); err != nil {
				t.Fatalf("marginLink() = %v, want nil", err)
			}
			if (dspReads > 0) != tc.wantDSPRead || (uspReads > 0) != tc.wantUSPRead {
				t.Errorf("reads (dsp=%d, usp=%d), want (dsp=%t, usp=%t)", dspReads, uspReads, tc.wantDSPRead, tc.wantUSPRead)
			}
			if tc.wantDSPRead && lt.dsp.isLMRReady() {
				t.Errorf("dsp.isLMRReady() = true, want false")
			}
			if tc.wantUSPRead && lt.usp.isLMRReady() {
				t.Errorf("usp.isLMRReady() = true, want false")
			}
		})
	}
}

func TestPrepLinkRefreshesWidthAfterHAWD(t *testing.T) {
	origInit, origTimeout, origPoll := hawdInitWait, hawdTrainTimeout, hawdPollInterval
	hawdInitWait = time.Millisecond
	hawdTrainTimeout = time.Second
	hawdPollInterval = time.Millisecond
	t.Cleanup(func() {
		hawdInitWait, hawdTrainTimeout, hawdPollInterval = origInit, origTimeout, origPoll
	})

	const pcieCap int32 = 0x70
	testCases := []struct {
		name           string
		initWidth      uint32
		dspMax, uspMax uint32
		initLnkCtl     uint16
		hawdWritable   bool
		lnkStaSeq      []uint16
		wantWidth      uint32
		wantGen        uint32
		wantSpeed      float64
		wantReady      bool
		wantMsgSubstr  string
		wantTrainPolls bool
	}{
		{
			name:           "HAWD upsizes narrowed link after training clears",
			initWidth:      4,
			dspMax:         16,
			uspMax:         16,
			hawdWritable:   true,
			lnkStaSeq:      []uint16{pci.ExpLnkStaTrain | 4<<LinkStatusWidthPos | Speed32G, 16<<LinkStatusWidthPos | Speed32G},
			wantWidth:      16,
			wantGen:        Speed32G,
			wantSpeed:      32e9,
			wantReady:      true,
			wantMsgSubstr:  "Link status refreshed after prepLink: gen5x4 -> gen5x16",
			wantTrainPolls: true,
		},
		{
			name:         "already at full link width skips training wait",
			initWidth:    8,
			dspMax:       16,
			uspMax:       8,
			hawdWritable: true,
			lnkStaSeq:    []uint16{8<<LinkStatusWidthPos | Speed32G},
			wantWidth:    8,
			wantGen:      Speed32G,
			wantSpeed:    32e9,
			wantReady:    true,
		},
		{
			name:         "HAWD hardwired zero skips training wait",
			initWidth:    4,
			dspMax:       16,
			uspMax:       16,
			hawdWritable: false,
			lnkStaSeq:    []uint16{4<<LinkStatusWidthPos | Speed32G},
			wantWidth:    4,
			wantGen:      Speed32G,
			wantSpeed:    32e9,
			wantReady:    true,
		},
		{
			name:          "speed drops below Gen4 marks port unready",
			initWidth:     4,
			dspMax:        16,
			uspMax:        16,
			hawdWritable:  true,
			lnkStaSeq:     []uint16{4<<LinkStatusWidthPos | 3},
			wantWidth:     4,
			wantGen:       3,
			wantSpeed:     0,
			wantReady:     false,
			wantMsgSubstr: "invalid for LMR (gen3x4)",
		},
		{
			name:          "0xFFFF Link Status aborts poll and marks port unready",
			initWidth:     4,
			dspMax:        16,
			uspMax:        16,
			hawdWritable:  true,
			lnkStaSeq:     []uint16{0xFFFF},
			wantWidth:     4,
			wantGen:       Speed32G,
			wantSpeed:     32e9,
			wantReady:     false,
			wantMsgSubstr: "0xFFFF",
		},
		{
			name:          "training timeout marks both ports unready",
			initWidth:     4,
			dspMax:        16,
			uspMax:        16,
			hawdWritable:  true,
			lnkStaSeq:     []uint16{pci.ExpLnkStaTrain | 4<<LinkStatusWidthPos | Speed32G},
			wantWidth:     4,
			wantGen:       Speed32G,
			wantSpeed:     32e9,
			wantReady:     false,
			wantMsgSubstr: "Link Training bit still Set",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.wantReady {
				hawdTrainTimeout = time.Second
			} else {
				hawdTrainTimeout = 5 * time.Millisecond
			}
			origRead, origWrite := readWord, writeWord
			t.Cleanup(func() { readWord, writeWord = origRead, origWrite })

			lnkCtl := tc.initLnkCtl
			staReads := 0
			writeWord = func(_ pci.Dev, addr int32, val uint16) {
				if addr == pcieCap+pci.ExpLnkCtl && tc.hawdWritable {
					lnkCtl = val
				}
			}
			readWord = func(_ pci.Dev, addr int32) uint16 {
				switch addr {
				case pcieCap + pci.ExpLnkCtl:
					return lnkCtl
				case pcieCap + pci.ExpLnkSta:
					idx := staReads
					if idx >= len(tc.lnkStaSeq) {
						idx = len(tc.lnkStaSeq) - 1
					}
					staReads++
					return tc.lnkStaSeq[idx]
				default:
					return 0
				}
			}

			lt := &linktest{
				dsp: &port{width: tc.initWidth, maxWidth: tc.dspMax, gen: Speed32G, speed: 32e9, pcieCapOffset: pcieCap, lmrAddr: fakeLMRAddr, testReady: true},
				usp: &port{isUSP: true, width: tc.initWidth, maxWidth: tc.uspMax, gen: Speed32G, speed: 32e9, pcieCapOffset: pcieCap, lmrAddr: fakeLMRAddr, testReady: true},
				pb:  &lmtpb.LinkMargin{},
			}
			lt.prepLink()

			if lt.dsp.width != tc.wantWidth || lt.dsp.gen != tc.wantGen || lt.dsp.speed != tc.wantSpeed {
				t.Errorf("dsp = (gen%dx%d, %.0f), want (gen%dx%d, %.0f)",
					lt.dsp.gen, lt.dsp.width, lt.dsp.speed, tc.wantGen, tc.wantWidth, tc.wantSpeed)
			}
			if got := lt.dsp.isLMRReady(); got != tc.wantReady {
				t.Errorf("dsp.isLMRReady() = %t, want %t (reason=%q)", got, tc.wantReady, lt.dsp.notReadyReason)
			}
			if got := lt.usp.isLMRReady(); got != tc.wantReady {
				t.Errorf("usp.isLMRReady() = %t, want %t (reason=%q)", got, tc.wantReady, lt.usp.notReadyReason)
			}
			if tc.wantTrainPolls && staReads < 4 {
				t.Errorf("ExpLnkSta reads = %d, want >= 4 (training poll + DSP/USP refresh)", staReads)
			}
			if !tc.wantTrainPolls && tc.wantReady && staReads != 2 {
				t.Errorf("ExpLnkSta reads = %d, want 2 (DSP/USP refresh only)", staReads)
			}
			if tc.wantMsgSubstr != "" && !strings.Contains(lt.pb.GetMessage(), tc.wantMsgSubstr) {
				t.Errorf("message = %q, want substring %q", lt.pb.GetMessage(), tc.wantMsgSubstr)
			}
		})
	}
}

func TestMarginLinkAfterHAWDUpsize(t *testing.T) {
	origInit, origTimeout, origPoll := hawdInitWait, hawdTrainTimeout, hawdPollInterval
	hawdInitWait = time.Millisecond
	hawdTrainTimeout = time.Second
	hawdPollInterval = time.Millisecond
	t.Cleanup(func() {
		hawdInitWait, hawdTrainTimeout, hawdPollInterval = origInit, origTimeout, origPoll
	})

	const pcieCap int32 = 0x70
	passEye := laneEye{
		tPos: func(s uint16) bool { return s <= 2 },
		tNeg: func(s uint16) bool { return s <= 2 },
	}
	f := newFakeLMR(map[uint32]laneEye{0: passEye, 1: passEye})
	captureOCP(t)
	origRead, origWrite := readWord, writeWord
	t.Cleanup(func() { readWord, writeWord = origRead, origWrite })

	var lnkCtl uint16
	upsized := false
	writeWord = func(dev pci.Dev, addr int32, val uint16) {
		if addr == pcieCap+pci.ExpLnkCtl {
			lnkCtl = val
			if val&pci.ExpLnkCtlHWAutWD != 0 {
				upsized = true
			}
			return
		}
		if addr < pci.ExtCapStart {
			return
		}
		f.write(dev, addr, val)
	}
	readWord = func(dev pci.Dev, addr int32) uint16 {
		switch addr {
		case pcieCap + pci.ExpLnkCtl:
			return lnkCtl
		case pcieCap + pci.ExpLnkSta:
			if upsized {
				return 2<<LinkStatusWidthPos | Speed16G
			}
			return 1<<LinkStatusWidthPos | Speed16G
		case fakeLMRAddr + pci.LMRPortSta:
			return pci.LMRPortStaReady
		case pci.RegVendorID, pci.RegDeviceID, pcieCap + pci.ExpLnkCtl2, pcieCap + pci.ExpLnkSta2:
			return 0
		default:
			return f.read(dev, addr)
		}
	}

	lt := &linktest{
		dsp: &port{width: 1, maxWidth: 2, gen: Speed16G, speed: 16e9, pcieCapOffset: pcieCap, lmrAddr: fakeLMRAddr, testReady: true},
		usp: &port{isUSP: true, width: 1, maxWidth: 2, gen: Speed16G, speed: 16e9, pcieCapOffset: pcieCap, lmrAddr: fakeLMRAddr, testReady: true},
		pb: &lmtpb.LinkMargin{
			TestSpecs: []*lmtpb.LinkMargin_TestSpec{
				{
					Receiver:     lmtpb.LinkMargin_R_DSP_A1.Enum(),
					Aspect:       lmtpb.LinkMargin_M_TIMING.Enum(),
					TargetOffset: proto.Uint32(1),
					ErrorLimit:   4,
					Samples:      1,
				},
			},
		},
		wg: new(sync.WaitGroup),
	}

	if err := lt.marginLink(); err != nil {
		t.Fatalf("marginLink() = %v, want nil", err)
	}

	if len(lt.pb.GetReceiverLanes()) != 2 {
		t.Fatalf("len(ReceiverLanes) = %d, want 2 (both lanes margined after HAWD upsize)", len(lt.pb.GetReceiverLanes()))
	}
	if strings.Contains(lt.pb.GetMessage(), "Link width/speed changed") {
		t.Errorf("unexpected false width-change error in message: %q", lt.pb.GetMessage())
	}
}

func TestGenToSpeed(t *testing.T) {
	testCases := []struct {
		gen       uint32
		wantSpeed float64
		wantOK    bool
	}{
		{3, 0, false},
		{Speed16G, 16e9, true},
		{Speed32G, 32e9, true},
		{Speed64G, 64e9, true},
	}
	for _, tc := range testCases {
		if speed, ok := genToSpeed(tc.gen); speed != tc.wantSpeed || ok != tc.wantOK {
			t.Errorf("genToSpeed(%d) = (%v, %t), want (%v, %t)", tc.gen, speed, ok, tc.wantSpeed, tc.wantOK)
		}
	}
}

func TestLinkMayUpsize(t *testing.T) {
	testCases := []struct {
		name                       string
		dspW, dspMax, uspW, uspMax uint32
		want                       bool
	}{
		{"unknown max width", 8, 0, 8, 0, true},
		{"dsp max only narrowed", 4, 16, 4, 0, true},
		{"dsp max only full", 16, 16, 16, 0, false},
		{"usp max only narrowed", 4, 0, 4, 8, true},
		{"usp max only full", 8, 0, 8, 8, false},
		{"both max uses min narrowed", 4, 16, 4, 8, true},
		{"both max uses min full", 8, 16, 8, 8, false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			lt := &linktest{
				dsp: &port{width: tc.dspW, maxWidth: tc.dspMax},
				usp: &port{width: tc.uspW, maxWidth: tc.uspMax},
			}
			if got := lt.linkMayUpsize(); got != tc.want {
				t.Errorf("linkMayUpsize() = %t, want %t", got, tc.want)
			}
		})
	}
}
