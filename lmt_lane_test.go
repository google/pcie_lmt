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
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	ocppb "ocpdiag/results_go_proto"
	lmtpb "lmt_go.proto"
)

// maxMargins bounds the points that fakeEye margins, so that a runaway offset sequence fails the
// test instead of hanging it.
const maxMargins = 64

// fakeEye fakes the margin points of a lane, and logs every margined offset as "+N" or "-N".
type fakeEye struct {
	t       *testing.T
	passPos func(steps uint16) bool
	passNeg func(steps uint16) bool
	errAt   map[uint16]bool // The offsets, including the direction bit, that return an error.
	// statusAt overrides the status at the offsets, including the direction bit.
	statusAt map[uint16]lmtpb.LinkMargin_Lane_MarginPoint_StatusEnum
	log      []string
}

func (f *fakeEye) margin(offset uint16) (*lmtpb.LinkMargin_Lane_MarginPoint, error) {
	if len(f.log) >= maxMargins {
		f.t.Fatalf("margined more than %d points: %v", maxMargins, f.log)
	}
	steps := offset &^ TimingDirMask
	sign, passed := "+", f.passPos(steps)
	if offset&TimingDirMask != 0 {
		sign, passed = "-", f.passNeg(steps)
	}
	f.log = append(f.log, fmt.Sprintf("%s%d", sign, steps))
	status := lmtpb.LinkMargin_Lane_MarginPoint_S_ERROR_OUT
	if passed {
		status = lmtpb.LinkMargin_Lane_MarginPoint_S_MARGINING
	}
	if s, ok := f.statusAt[offset]; ok {
		status = s
	}
	mp := &lmtpb.LinkMargin_Lane_MarginPoint{Steps: uint32(steps), Status: status}
	if f.errAt[offset] {
		return mp, fmt.Errorf("fake error at %s%d", sign, steps)
	}
	return mp, nil
}

func upTo(maxSteps uint16) func(uint16) bool {
	return func(steps uint16) bool { return steps <= maxSteps }
}

func never(uint16) bool { return false }

// runAspect margins the aspect as testAspect does.
func runAspect(t *aspect, margin marginFunc, msg *strings.Builder) {
	if t.eyeSizeMode {
		testEyeSize(t, margin, msg)
	} else {
		scanEye(t, margin, msg)
	}
}

// corners returns the steps of the [Pos/Neg][Pass/Fail] margin points, or -1 if not found.
func corners(t *aspect) [2][2]int {
	var c [2][2]int
	for pn := pos; pn <= neg; pn++ {
		for pf := pass; pf <= fail; pf++ {
			c[pn][pf] = -1
			if mp := t.mp[pn][pf]; mp != nil {
				c[pn][pf] = int(mp.GetSteps())
			}
		}
	}
	return c
}

func TestEyeMarginSequence(t *testing.T) {
	testCases := []struct {
		name        string
		t           aspect
		passPos     func(uint16) bool
		passNeg     func(uint16) bool
		errAt       map[uint16]bool
		statusAt    map[uint16]lmtpb.LinkMargin_Lane_MarginPoint_StatusEnum
		wantLog     []string
		wantCorners [2][2]int
		// wantAliased is whether both sides record the same points, as without independent
		// directions.
		wantAliased bool
		wantMsg     string
	}{
		{
			name:        "eye scan to target with independent directions",
			t:           aspect{indDir: true, start: 2, target: 6, step: 2},
			passPos:     upTo(4),
			passNeg:     upTo(2),
			wantLog:     []string{"+2", "-2", "+4", "-4", "+6"},
			wantCorners: [2][2]int{{4, 6}, {2, 4}},
		},
		{
			name:        "eye scan until fail without independent directions",
			t:           aspect{untilFail: true, start: 1, target: 10, step: 1},
			passPos:     upTo(3),
			passNeg:     upTo(0),
			wantLog:     []string{"+1", "+2", "+3", "+4"},
			wantCorners: [2][2]int{{3, 4}, {3, 4}},
			wantAliased: true,
		},
		{
			name:        "eye scan until both directions fail",
			t:           aspect{indDir: true, untilFail: true, start: 1, target: 10, step: 1},
			passPos:     upTo(1),
			passNeg:     upTo(2),
			wantLog:     []string{"+1", "-1", "+2", "-2", "-3"},
			wantCorners: [2][2]int{{1, 2}, {2, 3}},
		},
		{
			name:        "eye scan stops margining once failed without independent directions",
			t:           aspect{start: 1, target: 4, step: 1},
			passPos:     upTo(2),
			passNeg:     upTo(0),
			wantLog:     []string{"+1", "+2", "+3"},
			wantCorners: [2][2]int{{2, 3}, {2, 3}},
			wantAliased: true,
		},
		{
			name:        "eye scan clamps the last step to the target",
			t:           aspect{indDir: true, start: 1, target: 6, step: 4},
			passPos:     upTo(20),
			passNeg:     upTo(20),
			wantLog:     []string{"+1", "-1", "+5", "-5", "+6", "-6"},
			wantCorners: [2][2]int{{6, -1}, {6, -1}},
		},
		{
			name:        "eye scan continues the positive side after the negative side fails",
			t:           aspect{indDir: true, start: 1, target: 3, step: 1},
			passPos:     upTo(3),
			passNeg:     upTo(1),
			wantLog:     []string{"+1", "-1", "+2", "-2", "+3"},
			wantCorners: [2][2]int{{3, -1}, {1, 2}},
		},
		{
			name:        "eye scan at the target only",
			t:           aspect{indDir: true, start: 5, target: 5, step: 1},
			passPos:     upTo(20),
			passNeg:     upTo(0),
			wantLog:     []string{"+5", "-5"},
			wantCorners: [2][2]int{{5, -1}, {-1, 5}},
		},
		{
			name:        "eye size passing without independent directions",
			t:           aspect{eyeSizeMode: true, start: 9, step: 1},
			passPos:     upTo(5),
			passNeg:     upTo(0),
			wantLog:     []string{"+5"},
			wantCorners: [2][2]int{{5, -1}, {5, -1}},
			wantAliased: true,
		},
		{
			name:        "eye size failing without independent directions",
			t:           aspect{eyeSizeMode: true, start: 9, step: 1},
			passPos:     upTo(3),
			passNeg:     upTo(0),
			wantLog:     []string{"+5"},
			wantCorners: [2][2]int{{-1, 5}, {-1, 5}},
			wantAliased: true,
		},
		{
			name:        "eye size passing on both sides",
			t:           aspect{indDir: true, eyeSizeMode: true, start: 10, step: 1},
			passPos:     upTo(20),
			passNeg:     upTo(20),
			wantLog:     []string{"+5", "-5"},
			wantCorners: [2][2]int{{5, -1}, {5, -1}},
		},
		{
			name:        "eye size centered more positive",
			t:           aspect{indDir: true, eyeSizeMode: true, start: 10, step: 1},
			passPos:     upTo(20),
			passNeg:     upTo(3),
			wantLog:     []string{"+5", "-5", "-4", "-3", "+7"},
			wantCorners: [2][2]int{{7, -1}, {3, 4}},
		},
		{
			name:        "eye size redo of the positive side failing then passing",
			t:           aspect{indDir: true, eyeSizeMode: true, start: 10, step: 2},
			passPos:     upTo(5),
			passNeg:     upTo(3),
			wantLog:     []string{"+5", "-5", "-3", "+7", "+5"},
			wantCorners: [2][2]int{{5, 7}, {3, 5}},
		},
		{
			name:        "eye size clamps the positive side to the target",
			t:           aspect{indDir: true, eyeSizeMode: true, start: 10, target: 3, step: 3},
			passPos:     upTo(0),
			passNeg:     upTo(20),
			wantLog:     []string{"+5", "+3", "-7"},
			wantCorners: [2][2]int{{-1, 3}, {7, -1}},
		},
		{
			name:        "eye size failing down to the target",
			t:           aspect{indDir: true, eyeSizeMode: true, start: 10, target: 4, step: 1},
			passPos:     upTo(3),
			passNeg:     upTo(6),
			wantLog:     []string{"+5", "+4", "-6"},
			wantCorners: [2][2]int{{-1, 4}, {6, -1}},
		},
		{
			name:        "eye size failing below the step down to the target",
			t:           aspect{indDir: true, eyeSizeMode: true, start: 10, step: 2},
			passPos:     never,
			passNeg:     upTo(20),
			wantLog:     []string{"+5", "+3", "+1", "+0", "-10"},
			wantCorners: [2][2]int{{-1, 0}, {10, -1}},
		},
		{
			name:        "eye scan treats NAK and SETTING_UP as failing",
			t:           aspect{indDir: true, start: 1, target: 4, step: 1},
			passPos:     upTo(20),
			passNeg:     upTo(20),
			statusAt:    map[uint16]lmtpb.LinkMargin_Lane_MarginPoint_StatusEnum{2: lmtpb.LinkMargin_Lane_MarginPoint_S_NAK, 3 | TimingDirMask: lmtpb.LinkMargin_Lane_MarginPoint_S_SETTING_UP},
			wantLog:     []string{"+1", "-1", "+2", "-2", "-3"},
			wantCorners: [2][2]int{{1, 2}, {2, 3}},
		},
		{
			name:        "eye size treats UNKNOWN as failing",
			t:           aspect{indDir: true, eyeSizeMode: true, start: 6, step: 1},
			passPos:     upTo(20),
			passNeg:     upTo(20),
			statusAt:    map[uint16]lmtpb.LinkMargin_Lane_MarginPoint_StatusEnum{3: lmtpb.LinkMargin_Lane_MarginPoint_S_UNKNOWN},
			wantLog:     []string{"+3", "+2", "-4"},
			wantCorners: [2][2]int{{2, 3}, {4, -1}},
		},
		{
			name:        "eye size of odd steps starts from the positive half rounding up",
			t:           aspect{indDir: true, eyeSizeMode: true, start: 9, step: 1},
			passPos:     upTo(20),
			passNeg:     upTo(20),
			wantLog:     []string{"+5", "-4"},
			wantCorners: [2][2]int{{5, -1}, {4, -1}},
		},
		{
			name:        "eye scan until fail continues the positive side after the negative side fails",
			t:           aspect{indDir: true, untilFail: true, start: 1, target: 10, step: 1},
			passPos:     upTo(3),
			passNeg:     upTo(1),
			wantLog:     []string{"+1", "-1", "+2", "-2", "+3", "+4"},
			wantCorners: [2][2]int{{3, 4}, {1, 2}},
		},
		{
			name:        "eye size redo after the negative side clamps to the target",
			t:           aspect{indDir: true, eyeSizeMode: true, start: 10, target: 4, step: 2},
			passPos:     upTo(20),
			passNeg:     upTo(4),
			wantLog:     []string{"+5", "-5", "-4", "+6"},
			wantCorners: [2][2]int{{6, -1}, {4, 5}},
		},
		{
			name:        "margin errors accumulate in the message",
			t:           aspect{indDir: true, start: 2, target: 6, step: 2},
			passPos:     upTo(4),
			passNeg:     upTo(2),
			errAt:       map[uint16]bool{2: true, 4 | TimingDirMask: true},
			wantLog:     []string{"+2", "-2", "+4", "-4", "+6"},
			wantCorners: [2][2]int{{4, 6}, {2, 4}},
			wantMsg:     "fake error at +2 | fake error at -4 | ",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tc.t.dirmask = TimingDirMask
			f := &fakeEye{t: t, passPos: tc.passPos, passNeg: tc.passNeg, errAt: tc.errAt, statusAt: tc.statusAt}
			var msg strings.Builder
			runAspect(&tc.t, f.margin, &msg)
			if !slices.Equal(f.log, tc.wantLog) {
				t.Errorf("runAspect() margined %v, want %v", f.log, tc.wantLog)
			}
			if got := corners(&tc.t); got != tc.wantCorners {
				t.Errorf("runAspect() [Pos/Neg][Pass/Fail] steps = %v, want %v", got, tc.wantCorners)
			}
			aliased := tc.t.mp[pos] == tc.t.mp[neg]
			if aliased != tc.wantAliased {
				t.Errorf("runAspect() positive and negative points aliased = %t, want %t", aliased, tc.wantAliased)
			}
			if got := msg.String(); got != tc.wantMsg {
				t.Errorf("runAspect() message = %q, want %q", got, tc.wantMsg)
			}
		})
	}
}

// setErrorLimitCmd returns the Set Error Count Limit command to limit, addressed to the
// R_DSP_A1 receiver of the fake receiver, as written to the Margining Lane Control register.
func setErrorLimitCmd(limit uint16) uint16 {
	cmd := cmdRsp{rec: uint16(lmtpb.LinkMargin_R_DSP_A1), usage: UsageModel, typ: MarginTypeSet, payload: SetErrorCountLimit | limit}
	return cmd.encode()
}

// rptNumTimingStepsCmd returns the Report Number of Timing Steps command, addressed to the
// R_DSP_A1 receiver of the fake receiver, as written to the Margining Lane Control register.
func rptNumTimingStepsCmd() uint16 {
	cmd := cmdRsp{rec: uint16(lmtpb.LinkMargin_R_DSP_A1), usage: UsageModel, typ: MarginTypeReport, payload: RptNumTimingSteps}
	return cmd.encode()
}

// TestMarginLaneTrace pins the LMR commands that MarginLane writes to one lane.
func TestMarginLaneTrace(t *testing.T) {
	// The lane passes timing up to +4/-2 steps, and voltage up to +20/-3 steps.
	eye := laneEye{tPos: upTo(4), tNeg: upTo(2), vPos: upTo(20), vNeg: upTo(3)}
	tspec := &lmtpb.LinkMargin_TestSpec{
		StartOffset:  proto.Uint32(2),
		TargetOffset: proto.Uint32(6),
		Step:         proto.Uint32(2),
		ErrorLimit:   4,
	}
	// A 0.5 V eye is 10 voltage steps, margined from +5.
	vspec := &lmtpb.LinkMargin_TestSpec{
		EyeSize:    proto.Float32(0.5),
		ErrorLimit: 5,
	}
	tCmds := append([]string{"ErrorLimit=4"}, pointCmds("T+2", "T-2", "T+4", "T-4", "T+6")...)
	vCmds := append([]string{"ErrorLimit=5"}, pointCmds("V+5", "V-5", "V-4", "V-3", "V+7")...)
	testCases := []struct {
		name string
		// fail is the command that the lane fails, or 0.
		fail uint16
		// slow makes each step margin report Setting Up first, then Margining for a 4 ms dwell.
		slow      bool
		wantTrace []string
		wantErr   bool
		wantLane  bool // whether the lane result is gathered, i.e. ln.lane != nil.
		wantMsg   string
	}{
		{
			name:      "timing eye scan then voltage eye size",
			wantTrace: slices.Concat(paramCmds, tCmds, vCmds),
			wantLane:  true,
		},
		{
			name:      "timing eye scan then voltage eye size, setting up and dwelling",
			slow:      true,
			wantTrace: slices.Concat(paramCmds, tCmds, vCmds),
			wantLane:  true,
		},
		{
			name:      "set error limit fails",
			fail:      setErrorLimitCmd(5),
			wantTrace: slices.Concat(paramCmds, tCmds, []string{"ErrorLimit=5"}),
			wantErr:   true,
			wantMsg:   "LMR command failed",
		},
		{
			name:      "read lane parameters fails",
			fail:      rptNumTimingStepsCmd(),
			wantTrace: paramCmds[:5],
			wantErr:   true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeLMR(map[uint32]laneEye{0: eye})
			f.fail = func(_ uint32, raw uint16) bool { return raw == tc.fail }
			f.settingUp = tc.slow
			f.install(t)
			r := newFakeReceiver(1, false)
			ln := r.lanes[0]
			ln.Tspec = proto.Clone(tspec).(*lmtpb.LinkMargin_TestSpec)
			ln.Vspec = proto.Clone(vspec).(*lmtpb.LinkMargin_TestSpec)
			if tc.slow {
				ln.Tspec.Dwell = proto.Float32(0.004)
				ln.Vspec.Dwell = proto.Float32(0.004)
			}
			r.rxwg.Add(1)

			err := ln.MarginLane()

			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Errorf("MarginLane() error = %v, want error: %t", err, tc.wantErr)
			}
			if got := f.laneTrace(0); !slices.Equal(got, tc.wantTrace) {
				t.Errorf("MarginLane() wrote %q, want %q", got, tc.wantTrace)
			}
			if gotLane := ln.lane != nil; gotLane != tc.wantLane {
				t.Errorf("MarginLane() gathered lane = %t, want %t", gotLane, tc.wantLane)
			}
			if !strings.Contains(ln.msg, tc.wantMsg) {
				t.Errorf("MarginLane() message = %q, want it to contain %q", ln.msg, tc.wantMsg)
			}
		})
	}
}

func TestRequiredSteps(t *testing.T) {
	testCases := []struct {
		name      string
		eyeSize   float32
		maxOffset float32
		steps     uint32
		want      uint32
	}{
		{name: "rounded 6-decimal voltage 62 steps", eyeSize: 0.114815, maxOffset: 0.10, steps: 54, want: 62},
		{name: "rounded 6-decimal timing 28 steps", eyeSize: 0.400000, maxOffset: 0.50, steps: 35, want: 28},
		{name: "rounded 6-decimal 10 steps", eyeSize: 0.161290, maxOffset: 0.50, steps: 31, want: 10},
		{name: "rounded 6-decimal 6 steps", eyeSize: 0.096774, maxOffset: 0.50, steps: 31, want: 6},
		{name: "rounded 6-decimal 4 steps", eyeSize: 0.064516, maxOffset: 0.50, steps: 31, want: 4},
		{name: "rounded 6-decimal 2 steps", eyeSize: 0.032258, maxOffset: 0.50, steps: 31, want: 2},
		{name: "fractional step rounds up", eyeSize: 0.15, maxOffset: 0.50, steps: 31, want: 10},
		{name: "half-to-even tie rounds down (1/128 = 0.0078125)", eyeSize: 0.007813, maxOffset: 0.25, steps: 32, want: 2},
		{name: "half-to-even tie matches 0.007812", eyeSize: 0.007812, maxOffset: 0.25, steps: 32, want: 1},
		{name: "half-to-even odd tie rounds up (3/128 = 0.0234375)", eyeSize: 0.023438, maxOffset: 0.25, steps: 32, want: 3},
		{name: "zero eye_size", eyeSize: 0, maxOffset: 0.50, steps: 31, want: 0},
		{name: "sub-epsilon eye_size rounds to zero", eyeSize: 1e-8, maxOffset: 0.50, steps: 31, want: 0},
		{name: "zero step size exceeds max", eyeSize: 0.1, maxOffset: 0, steps: 10, want: 21},
		{name: "huge eye_size saturates uint32", eyeSize: 1e30, maxOffset: 0.50, steps: 10, want: math.MaxUint32},
		{name: "raw steps at uint32 max saturate", eyeSize: 1, maxOffset: 1, steps: math.MaxUint32, want: math.MaxUint32},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			a := aspect{maxOffset: tc.maxOffset, steps: tc.steps}
			if got := requiredSteps(tc.eyeSize, a.stepSize(), tc.steps); got != tc.want {
				t.Errorf("requiredSteps(%v, %v, %d) = %d, want %d", tc.eyeSize, a.stepSize(), tc.steps, got, tc.want)
			}
		})
	}
	if got := requiredSteps(1, 1/float64(math.MaxUint32-1), math.MaxUint32-1); got == math.MaxUint32 {
		t.Errorf("requiredSteps(1, 1/(MaxUint32-1), MaxUint32-1) = %d, want < %d", got, uint32(math.MaxUint32))
	}
}

func TestZeroStepsEyeSizeLaneFails(t *testing.T) {
	f := newFakeLMR(map[uint32]laneEye{0: {}})
	f.caps[RptNumTimingSteps] = 0
	f.install(t)
	ocp := captureOCP(t)
	r := newFakeReceiver(1, false)
	r.lanes[0].Tspec = &lmtpb.LinkMargin_TestSpec{EyeSize: proto.Float32(0.4), ErrorLimit: 4}

	r.marginLanes()
	got := r.diagnoseLanes(true, 0, 0)

	if len(got) != 1 || got[0].GetPass() || got[0].EyeWidth != nil {
		t.Fatalf("diagnoseLanes() = %v, want 1 lane with pass=false and eye_width unset", got)
	}
	if !strings.Contains(got[0].GetExtraInfo(), "required eye_size_steps 1 exceeds max capability 0") {
		t.Errorf("diagnoseLanes() extra_info = %q, want 1 required step exceeding capability 0", got[0].GetExtraInfo())
	}
	if out := ocp(); !strings.Contains(out, "pcie_lmt-rx_ln-fail") || strings.Contains(out, "pcie-lane-execution-error") {
		t.Errorf("OCP output = %s, want a FAIL diagnosis and no execution error", out)
	}
}

func TestDetermineMarginRange(t *testing.T) {
	testCases := []struct {
		name       string
		spec       *lmtpb.LinkMargin_TestSpec
		steps      uint32
		maxOffset  float32
		wantMode   string // "eyesize", "target", "eyescan", "skip"
		wantStart  uint16
		wantTarget uint16
		wantReq    uint32
		wantPass   bool
	}{
		{"eye_size_steps direct", &lmtpb.LinkMargin_TestSpec{EyeSizeSteps: proto.Uint32(14)}, 10, 0.5, "eyesize", 14, 0, 14, true},
		{"float eye_size 6-dec boundary", &lmtpb.LinkMargin_TestSpec{EyeSize: proto.Float32(0.114815)}, 54, 0.1, "eyesize", 62, 0, 62, true},
		{"target < reqSteps/2 enters eyesize", &lmtpb.LinkMargin_TestSpec{EyeSizeSteps: proto.Uint32(10), TargetOffset: proto.Uint32(4)}, 10, 0.5, "eyesize", 10, 4, 10, true},
		{"target == reqSteps/2 enters target", &lmtpb.LinkMargin_TestSpec{EyeSizeSteps: proto.Uint32(10), TargetOffset: proto.Uint32(5)}, 10, 0.5, "target", 5, 5, 10, true},
		{"reqSteps > 2*steps skips eyesize", &lmtpb.LinkMargin_TestSpec{EyeSizeSteps: proto.Uint32(21)}, 10, 0.5, "skip", 0, 0, 21, false},
		{"reqSteps > 2*steps scans exploration", &lmtpb.LinkMargin_TestSpec{StartOffset: proto.Uint32(1), EyeSizeSteps: proto.Uint32(25)}, 10, 0.5, "eyescan", 1, 10, 25, false},
		{"startWithoutTarget steps=0 skips", &lmtpb.LinkMargin_TestSpec{StartOffset: proto.Uint32(1), EyeSize: proto.Float32(0.4)}, 0, 0.5, "skip", 0, 0, 1, false},
		{"target without eye_size resets reqSteps", &lmtpb.LinkMargin_TestSpec{TargetOffset: proto.Uint32(5)}, 10, 0.5, "target", 5, 5, 0, true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ln := &Lane{Pass: true}
			a := &aspect{spec: proto.Clone(tc.spec).(*lmtpb.LinkMargin_TestSpec), steps: tc.steps, maxOffset: tc.maxOffset, reqSteps: 99, skipEyeSizeMargin: true}
			ln.determineMarginRange(a)
			gotMode := "other"
			switch {
			case a.skipEyeSizeMargin:
				gotMode = "skip"
			case a.eyeSizeMode:
				gotMode = "eyesize"
			case a.targetMode:
				gotMode = "target"
			case a.eyeScanMode:
				gotMode = "eyescan"
			}
			if gotMode != tc.wantMode || a.start != tc.wantStart || a.target != tc.wantTarget || a.reqSteps != tc.wantReq || ln.Pass != tc.wantPass {
				t.Errorf("determineMarginRange() = (%s, start=%d, target=%d, req=%d, pass=%t), want (%s, %d, %d, %d, %t)",
					gotMode, a.start, a.target, a.reqSteps, ln.Pass, tc.wantMode, tc.wantStart, tc.wantTarget, tc.wantReq, tc.wantPass)
			}
			if a.errOutOK != (a.eyeSizeMode || a.eyeScanMode) {
				t.Errorf("determineMarginRange() errOutOK = %t in %s mode, want ERROR_OUT allowed only in eyesize or eyescan mode", a.errOutOK, gotMode)
			}
			hasEyeSpec := tc.spec.EyeSize != nil || tc.spec.EyeSizeSteps != nil
			if hasEyeSpec && (a.spec.EyeSizeSteps == nil || a.spec.GetEyeSizeSteps() != tc.wantReq) {
				t.Errorf("spec.EyeSizeSteps = %v, want %d", a.spec.EyeSizeSteps, tc.wantReq)
			} else if !hasEyeSpec && a.spec.EyeSizeSteps != nil {
				t.Errorf("spec.EyeSizeSteps = %v, want nil", a.spec.EyeSizeSteps)
			}
		})
	}
}

func TestEyeSizeClampAndOutOfBounds(t *testing.T) {
	t.Run("scanInwards clamps neg and redo pos to lane steps", func(t *testing.T) {
		for _, tc := range []struct {
			name             string
			passPos, passNeg func(uint16) bool
			wantLog          []string
		}{
			{"neg start clamped", upTo(2), upTo(10), []string{"+8", "+6", "+4", "+2", "-10"}},
			{"redo pos start clamped", upTo(10), upTo(3), []string{"+8", "-8", "-6", "-4", "-2", "+10"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a := aspect{indDir: true, eyeSizeMode: true, steps: 10, start: 16, step: 2, dirmask: TimingDirMask}
				f := &fakeEye{t: t, passPos: tc.passPos, passNeg: tc.passNeg}
				var msg strings.Builder
				testEyeSize(&a, f.margin, &msg)
				if !slices.Equal(f.log, tc.wantLog) {
					t.Errorf("testEyeSize() margined %v, want %v", f.log, tc.wantLog)
				}
			})
		}
	})

	t.Run("reqSteps > 2*steps fails without dropping lane", func(t *testing.T) {
		f := newFakeLMR(map[uint32]laneEye{0: {tPos: upTo(10), tNeg: upTo(10)}})
		f.install(t)
		r := newFakeReceiver(1, false)
		ln := r.lanes[0]
		ln.Tspec = &lmtpb.LinkMargin_TestSpec{EyeSizeSteps: proto.Uint32(25), ErrorLimit: 4}
		ln.Vspec = &lmtpb.LinkMargin_TestSpec{EyeSize: proto.Float32(1.25), ErrorLimit: 4}
		r.rxwg.Add(1)
		if err := ln.MarginLane(); err != nil {
			t.Fatalf("MarginLane() = %v, want nil", err)
		}
		if ln.lane == nil || ln.Pass || ln.eyeWidthSteps != nil || ln.Tspec.GetEyeSizeSteps() != 25 {
			t.Errorf("MarginLane() state: lane=%t Pass=%t eyeWidthSteps=%v specSteps=%d",
				ln.lane != nil, ln.Pass, ln.eyeWidthSteps, ln.Tspec.GetEyeSizeSteps())
		}
		if !strings.Contains(ln.msg, " 25 exceeds max capability 20 | ") {
			t.Errorf("MarginLane() message = %q, want 25 required steps exceeding capability 20", ln.msg)
		}
		if got := ln.GatherResult(); got.EyeWidth != nil || got.EyeHeight != nil {
			t.Errorf("GatherResult() = (EyeWidth %v, EyeHeight %v), want both unset for skipped aspects", got.EyeWidth, got.EyeHeight)
		}
		if got := f.laneTrace(0); !slices.Equal(got, paramCmds) {
			t.Errorf("MarginLane() trace = %q, want only paramCmds", got)
		}
	})

	t.Run("reqSteps > 2*steps in marginInTurn keeps sibling lane healthy", func(t *testing.T) {
		f := newFakeLMR(map[uint32]laneEye{0: {tPos: upTo(10), tNeg: upTo(10)}, 1: {tPos: upTo(10), tNeg: upTo(10)}})
		f.install(t)
		ocp := captureOCP(t)
		r := newFakeReceiver(2, false)
		r.lanes[0].Tspec = &lmtpb.LinkMargin_TestSpec{EyeSize: proto.Float32(1.25), ErrorLimit: 4}
		r.lanes[1].Tspec = &lmtpb.LinkMargin_TestSpec{EyeSize: proto.Float32(0.5), ErrorLimit: 4}
		r.marginLanes()
		if r.lanes[0].lane == nil || r.lanes[0].Pass {
			t.Errorf("lane 0: gathered=%t Pass=%t, want true, false", r.lanes[0].lane != nil, r.lanes[0].Pass)
		}
		if r.lanes[1].lane == nil || !r.lanes[1].Pass {
			t.Errorf("lane 1: gathered=%t Pass=%t, want true, true", r.lanes[1].lane != nil, r.lanes[1].Pass)
		}
		if w0, w1 := r.lanes[0].GatherResult().EyeWidth, r.lanes[1].GatherResult().EyeWidth; w0 != nil || w1 == nil {
			t.Errorf("GatherResult() EyeWidth: lane 0 = %v, lane 1 = %v, want nil, non-nil", w0, w1)
		}
		if got := f.laneTrace(0); !slices.Equal(got, paramCmds) {
			t.Errorf("lane 0 trace = %q, want only paramCmds", got)
		}
		if strings.Contains(ocp(), "pcie-lane-execution-error") {
			t.Errorf("marginLanes() emitted unexpected execution error artifact: %s", ocp())
		}
	})

	t.Run("MarginLane rejects invalid specs", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			spec    *lmtpb.LinkMargin_TestSpec
			wantErr string
		}{
			{"negative eye_size", &lmtpb.LinkMargin_TestSpec{EyeSize: proto.Float32(-0.1)}, "invalid eye_size"},
			{"both eye_size and eye_size_steps", &lmtpb.LinkMargin_TestSpec{EyeSize: proto.Float32(0.4), EyeSizeSteps: proto.Uint32(10)}, "cannot set both"},
			{"eye_size_steps exceeds uint16", &lmtpb.LinkMargin_TestSpec{EyeSizeSteps: proto.Uint32(math.MaxUint16 + 1)}, "invalid eye_size_steps"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newFakeLMR(map[uint32]laneEye{0: {}})
				f.install(t)
				r := newFakeReceiver(1, false)
				r.lanes[0].Tspec = tc.spec
				r.rxwg.Add(1)
				if err := r.lanes[0].MarginLane(); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("MarginLane() = %v, want error containing %q", err, tc.wantErr)
				}
			})
		}
	})
}

func TestOutputEyeSizeArtifact(t *testing.T) {
	mp := func(steps uint32) *lmtpb.LinkMargin_Lane_MarginPoint {
		return &lmtpb.LinkMargin_Lane_MarginPoint{Steps: steps}
	}
	aliased5 := mp(5)
	step62 := float64(float32(62.0 * (float64(float32(0.10)) / 54.0)))
	eyeSpec := func(v float32) *lmtpb.LinkMargin_TestSpec {
		return &lmtpb.LinkMargin_TestSpec{EyeSize: proto.Float32(v)}
	}
	stepsSpec := func(n uint32) *lmtpb.LinkMargin_TestSpec {
		return &lmtpb.LinkMargin_TestSpec{EyeSizeSteps: proto.Uint32(n)}
	}
	widthNames := []string{"LN=00;Eye-Width", "LN=00;Eye-Width-Steps"}
	stepsVals10 := []*float64{nil, proto.Float64(10)}
	stepsVals0 := []*float64{nil, proto.Float64(0)}
	testCases := []struct {
		name          string
		vNotT         bool
		steps         uint32
		maxOffset     float32
		spec          *lmtpb.LinkMargin_TestSpec
		reqSteps      uint32
		posMP, negMP  *lmtpb.LinkMargin_Lane_MarginPoint
		wantPass      bool
		wantEyeSteps  *uint32
		wantNames     []string
		wantVals      []*float64
		wantSecondVal float64
		wantSize      float32
	}{
		{
			"float eye_size 6-dec boundary passes via integer steps", true, 54, 0.10,
			&lmtpb.LinkMargin_TestSpec{EyeSize: proto.Float32(0.114815), EyeSizeSteps: proto.Uint32(62)},
			62, mp(31), mp(31), true, proto.Uint32(62), []string{"LN=00;Eye-Height"}, []*float64{proto.Float64(step62)}, 0, 0.11481482,
		},
		{
			"float eye_size fractional step keeps eye_size validator", false, 31, 0.50,
			&lmtpb.LinkMargin_TestSpec{EyeSize: proto.Float32(0.15), EyeSizeSteps: proto.Uint32(10)},
			10, mp(5), mp(5), true, proto.Uint32(10), []string{"LN=00;Eye-Width"}, []*float64{proto.Float64(float64(float32(0.15)))}, 0, 0.16129032,
		},
		{
			"float eye_size fail keeps UI validator", false, 10, 0.50,
			&lmtpb.LinkMargin_TestSpec{EyeSize: proto.Float32(0.50), EyeSizeSteps: proto.Uint32(10)},
			10, mp(4), mp(5), false, proto.Uint32(9), []string{"LN=00;Eye-Width"}, []*float64{proto.Float64(0.5)}, 0, 0.45,
		},
		{"steps=0 keeps eye_size validator", false, 0, 0.50, eyeSpec(0.34), 1, nil, nil, false, nil, []string{"LN=00;Eye-Width"}, []*float64{proto.Float64(float64(float32(0.34)))}, 0, 0},
		{"zero stepSize keeps eye_size validator", false, 10, 0, eyeSpec(0.34), 10, nil, nil, false, nil, []string{"LN=00;Eye-Width"}, []*float64{proto.Float64(float64(float32(0.34)))}, 0, 0},
		{"reqSteps > 2*steps keeps eye_size validator", false, 10, 0.50, eyeSpec(1e30), math.MaxUint32, mp(5), mp(5), false, proto.Uint32(10), []string{"LN=00;Eye-Width"}, []*float64{proto.Float64(float64(float32(1e30)))}, 0, 0.5},
		{"reqSteps == 2*steps lowers validator", false, 3, 0.10, eyeSpec(0.2000004), 6, mp(3), mp(3), true, proto.Uint32(6), []string{"LN=00;Eye-Width"}, []*float64{proto.Float64(float64(float32(0.20)))}, 0, 0.2},
		{"eye_size_steps pass emits Steps artifact", false, 10, 0.50, stepsSpec(10), 10, mp(5), mp(5), true, proto.Uint32(10), widthNames, stepsVals10, 10, 0.5},
		{"eye_size_steps fail", false, 10, 0.50, stepsSpec(10), 10, mp(4), mp(5), false, proto.Uint32(9), widthNames, stepsVals10, 9, 0.45},
		{"non-independent direction doubles aliased pass point", false, 10, 0.50, stepsSpec(10), 10, aliased5, aliased5, true, proto.Uint32(10), widthNames, stepsVals10, 10, 0.5},
		{"step-0 reqSteps=0 both pass", false, 10, 0.50, stepsSpec(0), 0, mp(0), mp(0), true, proto.Uint32(0), widthNames, stepsVals0, 0, 0},
		{"step-0 reqSteps=0 one side ERROR_OUT fails", false, 10, 0.50, stepsSpec(0), 0, mp(0), nil, false, nil, widthNames, stepsVals0, 0, 0},
		{
			"eyeScanMode reqSteps=0 single-sided positive passes", false, 10, 0.50,
			&lmtpb.LinkMargin_TestSpec{StartOffset: proto.Uint32(1), EyeSizeSteps: proto.Uint32(0)},
			0, mp(5), nil, true, proto.Uint32(5), widthNames, stepsVals0, 5, 0.25,
		},
		{"reqSteps>0 off-centered single side passes", false, 10, 0.50, stepsSpec(10), 10, nil, mp(10), true, proto.Uint32(10), widthNames, stepsVals10, 10, 0.5},
		{"reqSteps>0 both ERROR_OUT fails and unsets steps", false, 10, 0.50, stepsSpec(10), 10, nil, nil, false, nil, widthNames, stepsVals10, 0, 0},
		{"eye scan without eye_size emits no validator", false, 10, 0.50, &lmtpb.LinkMargin_TestSpec{StartOffset: proto.Uint32(1)}, 0, mp(4), nil, true, proto.Uint32(4), []string{"LN=00;Eye-Width"}, []*float64{nil}, 0, 0.2},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ocp := captureOCP(t)
			mStep := &ocppb.TestStepArtifact{}
			ln := &Lane{Pass: true, rx: &receiver{hwinfo: fakeHWInfo}, mStepArti: mStep, stepArtiOut: &ocppb.OutputArtifact{Artifact: &ocppb.OutputArtifact_TestStepArtifact{TestStepArtifact: mStep}}}
			a := &aspect{VnotT: tc.vNotT, steps: tc.steps, maxOffset: tc.maxOffset, spec: tc.spec, reqSteps: tc.reqSteps}
			a.mp[pos][pass], a.mp[neg][pass] = tc.posMP, tc.negMP
			m := &ocppb.Measurement{HardwareInfoId: fakeHWInfo}
			mStep.Artifact = &ocppb.TestStepArtifact_Measurement{Measurement: m}

			ln.outputEyeSizeArtifact(m, a)

			if ln.Pass != tc.wantPass {
				t.Errorf("Pass = %t, want %t", ln.Pass, tc.wantPass)
			}
			gotSteps := ln.eyeWidthSteps
			if tc.vNotT {
				gotSteps = ln.eyeHeightSteps
			}
			if (gotSteps == nil) != (tc.wantEyeSteps == nil) || (gotSteps != nil && *gotSteps != *tc.wantEyeSteps) {
				t.Errorf("eyeSteps = %v, want %v", gotSteps, tc.wantEyeSteps)
			}
			var ms []*ocppb.Measurement
			for _, line := range bytes.Split(bytes.TrimSpace([]byte(ocp())), []byte("\n")) {
				if len(line) == 0 {
					continue
				}
				arti := &ocppb.OutputArtifact{}
				if err := protojson.Unmarshal(line, arti); err != nil {
					t.Fatalf("protojson.Unmarshal() failed: %v", err)
				}
				ms = append(ms, arti.GetTestStepArtifact().GetMeasurement())
			}
			if len(ms) != len(tc.wantNames) {
				t.Fatalf("emitted %d OCP measurements, want %d", len(ms), len(tc.wantNames))
			}
			size, unit := ln.eyeWidth, "Unit=UI;"
			if tc.vNotT {
				size, unit = ln.eyeHeight, "Unit=V;"
			}
			gotVal := ms[0].GetValue().GetNumberValue()
			if gotVal != float64(tc.wantSize) || size != tc.wantSize || !strings.HasPrefix(ms[0].GetUnit(), unit) {
				t.Errorf("measurement (value, unit) = (%v, %q), eye size = %v, want (%v, prefix %q)", gotVal, ms[0].GetUnit(), size, tc.wantSize, unit)
			}
			for i, wantName := range tc.wantNames {
				if ms[i].GetName() != wantName {
					t.Errorf("measurement[%d] name = %q, want %q", i, ms[i].GetName(), wantName)
				}
				vals := ms[i].GetValidators()
				if tc.wantVals[i] == nil {
					if len(vals) != 0 {
						t.Errorf("measurement[%d] got %d validators, want 0", i, len(vals))
					}
					continue
				}
				if len(vals) != 1 {
					t.Errorf("measurement[%d] got %d validators, want 1", i, len(vals))
					continue
				}
				if vals[0].GetType() != ocppb.Validator_GREATER_THAN_OR_EQUAL || vals[0].GetValue().GetNumberValue() != *tc.wantVals[i] {
					t.Errorf("validator[%d] = (%v, %v), want (GREATER_THAN_OR_EQUAL, %v)",
						i, vals[0].GetType(), vals[0].GetValue().GetNumberValue(), *tc.wantVals[i])
				}
				if got := ms[i].GetValue().GetNumberValue(); tc.wantPass && got < *tc.wantVals[i] {
					t.Errorf("passing measurement[%d] value %v < validator %v", i, got, *tc.wantVals[i])
				}
			}
			if len(ms) == 2 && (!strings.HasPrefix(ms[1].GetUnit(), "Unit=Steps;") || ms[1].GetValue().GetNumberValue() != tc.wantSecondVal) {
				t.Errorf("steps artifact = (unit=%q, val=%v), want (Unit=Steps;..., %v)",
					ms[1].GetUnit(), ms[1].GetValue().GetNumberValue(), tc.wantSecondVal)
			}
		})
	}
}
