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

// Lane-level margining operations.

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	log "github.com/golang/glog"
	structpb "google.golang.org/protobuf/types/known/structpb"
	pbj "google.golang.org/protobuf/encoding/protojson"
	ocppb "ocpdiag/results_go_proto"
	lmtpb "lmt_go.proto"
	pci "pciutils"
)

// Pass/Fail enum
const (
	pass = iota // 0
	fail        // 1
)

// Pos/Neg enum
const (
	pos = iota // 0
	neg        // 1
)

// /////////////////////////////////////////////////////////////////////////////////////////////////

// A Lane conducts a series of timing/voltage margining points
type Lane struct {
	cfg             *lmtpb.LinkMargin // The test configuration protobuf.
	dev             pci.Dev           // The PCI config access for the port.
	laneNumber      uint32
	lmrLaneIndex    uint32                        // 0-based LMR register lane index; valid only when hasLMRLaneIndex is true.
	hasLMRLaneIndex bool                          // Whether lmrLaneIndex is valid in extended config space.
	addr            int32                         // The lane address in the LMR config space.
	rec             lmtpb.LinkMargin_ReceiverEnum // the enumerated receiver number at the 6 Rx points on a link.
	rx              *receiver
	speed           float64                // bps: Gen4:16E9, Gen5:32E9, Gen6:64E9
	lane            *lmtpb.LinkMargin_Lane // The lane result protobuf.
	// The following are result messages under the lane protobuf.
	param     *lmtpb.LinkMargin_Lane_Parameters
	Vspec     *lmtpb.LinkMargin_TestSpec
	Tspec     *lmtpb.LinkMargin_TestSpec
	tsteps    []*lmtpb.LinkMargin_Lane_MarginPoint
	vsteps    []*lmtpb.LinkMargin_Lane_MarginPoint
	msg       string
	Pass      bool            // This member exports the pass/fail status of the lane.
	rxwg      *sync.WaitGroup // Wait for the receiver port.
	linkwg    *sync.WaitGroup // Wait for all links.
	eyeWidth  float32
	eyeHeight float32
	// tSkipped and vSkipped report whether timing and voltage margining are skipped, which leaves
	// eye_width and eye_height unset.
	tSkipped bool
	vSkipped bool
	// OCP JSON message output
	stepArtiOut *ocppb.OutputArtifact
	mStepArti   *ocppb.TestStepArtifact
	statusVal   *ocppb.Validator
	berVal      *ocppb.Validator
}

// lmrLaneAddr returns the config-space offset of the Margining Lane Control register
// for the 0-based LMR register lane index (4 bytes per lane after the 8-byte header).
func lmrLaneAddr(lmrAddr int32, lane int) int32 {
	return lmrAddr + 8 + int32(lane)*4
}

// Init initialized a new Lane instance with the test setup.
func (ln *Lane) Init(
	cfg *lmtpb.LinkMargin,
	dev pci.Dev,
	laneNumber int,
	addr int32,
	rec lmtpb.LinkMargin_ReceiverEnum,
	speed float64,
	rxwg *sync.WaitGroup,
	linkwg *sync.WaitGroup,
	rx *receiver) {

	ln.cfg = cfg
	ln.dev = dev
	ln.laneNumber = uint32(laneNumber)
	ln.setLMRLane(addr, laneNumber)
	ln.speed = speed
	ln.rec = rec
	ln.Pass = true
	ln.rxwg = rxwg
	ln.linkwg = linkwg
	ln.lane = nil
	ln.param = nil
	ln.Vspec = nil
	ln.Tspec = nil
	ln.tsteps = nil
	ln.vsteps = nil
	ln.rx = rx

	// OCP JSON message output
	ln.mStepArti = &ocppb.TestStepArtifact{
		Artifact:   &ocppb.TestStepArtifact_Measurement{Measurement: nil},
		TestStepId: ln.rx.hwinfo,
	}

	ln.stepArtiOut = &ocppb.OutputArtifact{
		Artifact: &ocppb.OutputArtifact_TestStepArtifact{TestStepArtifact: ln.mStepArti},
	}
}

// setLMRLane sets the LMR register offset for lane and records the 0-based
// slot index when the 4-byte register fits within PCIe extended config space.
func (ln *Lane) setLMRLane(lmrAddr int32, lane int) {
	ln.addr = lmrLaneAddr(lmrAddr, lane)
	if lmrAddr >= pci.ExtCapStart && lmrAddr <= pci.ExtConfigSpaceSize-12 &&
		lane >= 0 && lane <= int(pci.ExtConfigSpaceSize-4-lmrAddr-8)/4 {
		ln.lmrLaneIndex = uint32(lane)
		ln.hasLMRLaneIndex = true
		return
	}
	ln.hasLMRLaneIndex = false
}

// laneRepr returns a formatted string identifying the BDF, Receiver, and Lane.
func (ln *Lane) laneRepr() string {
	bdfStr := "invalid"
	if ln.dev.Valid() {
		bdfStr = ln.dev.BDFString()
	}
	rxStr := strings.TrimPrefix(ln.rec.String(), "R_")
	laneNum := ln.laneNumber
	return fmt.Sprintf("BDF[%s]; Rx[%s]; Lane[%d]", bdfStr, rxStr, laneNum)
}

const (
	// MaxTimingOffset is between 20 and 50; default to the max.
	defaultMaxTimingOffset = 50
	// MaxVoltageOffset is between 5 and 50; default to the max.
	defaultMaxVoltageOffset = 50
)

// This is a test config to distinguish between timing and voltage margining.
type aspect struct {
	VnotT             bool
	spec              *lmtpb.LinkMargin_TestSpec
	steps             uint32
	maxOffset         float32
	rate              uint32
	indDir            bool // independent left/right or up/down
	dirmask           uint16
	mp                [2][2]*lmtpb.LinkMargin_Lane_MarginPoint // [Pos/Neg][Pass/Fail]
	dwell             time.Duration
	bitCount          float64
	sps               float64
	berThresh         float64
	start             uint16
	target            uint16
	step              uint16
	eyeScanMode       bool
	targetMode        bool
	eyeSizeMode       bool
	untilFail         bool
	errOutOK          bool
	reqSteps          uint32
	skipEyeSizeMargin bool
}

// stepSize returns the physical size (UI or V) of one margining step.
func (t *aspect) stepSize() float64 {
	if t.steps == 0 {
		return 0
	}
	return float64(t.maxOffset) / float64(t.steps)
}

// round6 rounds x to 6 decimal places using IEEE 754 round-half-to-even; FormatFloat output always parses.
func round6(x float64) float64 {
	r, _ := strconv.ParseFloat(strconv.FormatFloat(x, 'f', 6, 64), 64)
	return r
}

// requiredSteps converts a physical eye_size threshold into the minimum number
// of integer steps whose physical size rounds (at 6 decimals, half-to-even) to
// at least eyeSize.
func requiredSteps(eyeSize float32, step float64, maxSteps uint32) uint32 {
	target := round6(float64(eyeSize))
	if target <= 0 {
		return 0
	}
	if step <= 0 {
		return uint32(min(uint64(maxSteps)*2+1, math.MaxUint32))
	}
	raw := float64(eyeSize) / step
	if math.IsNaN(raw) || raw >= float64(math.MaxUint32) {
		return math.MaxUint32
	}
	cand := uint64(math.Ceil(raw))
	for cand > 0 && round6(float64(float32(float64(cand-1)*step))) >= target {
		cand--
	}
	return uint32(cand)
}

// MarginLane performs series of margining at steps.
func (ln *Lane) MarginLane() error {
	// Reads Lane parameters
	if err := ln.readLaneParameters(); err != nil {
		log.Errorf("%s: Failed to read lane parameters: %v", ln.laneRepr(), err)
		ln.rxwg.Done()
		return err
	}

	ln.rxwg.Done()
	// Waits for all the lanes (if in parallel) to finish reading the parameter.
	ln.rxwg.Wait()
	ln.linkwg.Wait()

	return ln.marginAspects(func() {})
}

// marginAspects margins the timing and/or voltage aspects of the lane in order, once its
// parameters are read. It calls endTurn after each margin point. It must not wait on other lanes,
// e.g. on rxwg or linkwg: marginInTurn runs the lanes as coroutines, one at a time, so such a wait
// deadlocks the round robin.
func (ln *Lane) marginAspects(endTurn func()) error {
	var msg strings.Builder
	defer func() {
		ln.msg = msg.String()
	}()

	aspects := ln.prepareMarginTests(&msg)

	// Executes the prepared test specs.
	for i := range aspects {
		if err := ln.testAspect(&aspects[i], &msg, endTurn); err != nil {
			// Log error and continue to next test type if desired, or return error to stop all tests.
			log.Errorf("%s: Error executing test: %v", ln.laneRepr(), err)
			return err
		}
	}

	// ln.lane != nil is an indication that the margining is done maturely.
	ln.lane = new(lmtpb.LinkMargin_Lane)

	return nil
}

// readLaneParameters() reads the Lane margining capability parameters from each
// Lane.
func (ln *Lane) readLaneParameters() error {
	param := new(lmtpb.LinkMargin_Lane_Parameters)
	ln.param = param

	var rsp *cmdRsp
	var err error
	var cmd cmdRsp

	// clears error logs and sets the lane to normal settings.
	cmd.rec = uint16(ln.rec)
	cmd.usage = UsageModel
	cmd.typ = MarginTypeSet
	cmd.payload = SetClearErrorLog
	if err := ln.lmrCmdRspEcho(&cmd); err != nil {
		return fmt.Errorf("failed to clear error log: %w", err)
	}
	cmd.payload = SetGoToNormalSettings
	if err := ln.lmrCmdRspEcho(&cmd); err != nil {
		return fmt.Errorf("failed to set to normal settings: %w", err)
	}

	cmd.rec = uint16(ln.rec)
	cmd.usage = UsageModel
	cmd.typ = MarginTypeReport
	cmd.payload = RptControlCapabilities
	if rsp, err = ln.lmrCmdRsp(&cmd); err != nil {
		return err
	}
	param.IndErrorSampler = (rsp.payload & MskIndErrorSampler) != 0
	param.SampleReportingMethod = (rsp.payload & MskSampleReportingMethod) != 0
	param.IndLeftRightTiming = (rsp.payload & MskIndLeftRightTiming) != 0
	param.IndUpDownVoltage = (rsp.payload & MskIndUpDownVoltage) != 0
	param.VoltageSupported = (rsp.payload & MskVoltageSupported) != 0

	cmd.payload = RptNumVoltageSteps
	if rsp, err = ln.lmrCmdRsp(&cmd); err != nil {
		return err
	}
	param.NumVoltageSteps = uint32(rsp.payload & MskNumVoltageSteps)

	cmd.payload = RptNumTimingSteps
	if rsp, err = ln.lmrCmdRsp(&cmd); err != nil {
		return err
	}
	param.NumTimingSteps = uint32(rsp.payload & MskNumTimingSteps)

	cmd.payload = RptMaxTimingOffset
	if rsp, err = ln.lmrCmdRsp(&cmd); err != nil {
		return err
	}
	param.MaxTimingOffset = uint32(rsp.payload & MskMaxTimingOffset)
	// 0 may be reported if the vendor chooses not to report the offset. Then default to the max.
	if param.MaxTimingOffset == 0 {
		param.MaxTimingOffset = defaultMaxTimingOffset
	}

	cmd.payload = RptMaxVoltageOffset
	if rsp, err = ln.lmrCmdRsp(&cmd); err != nil {
		return err
	}
	param.MaxVoltageOffset = uint32(rsp.payload & MskMaxVoltageOffset)
	// 0 may be reported if the vendor chooses not to report the offset. Then default to the max.
	if param.MaxVoltageOffset == 0 {
		param.MaxVoltageOffset = defaultMaxVoltageOffset
	}

	cmd.payload = RptSamplingRateVoltage
	if rsp, err = ln.lmrCmdRsp(&cmd); err != nil {
		return err
	}
	param.SamplingRateVoltage = uint32(rsp.payload & MskSamplingRateVoltage)

	cmd.payload = RptSamplingRateTiming
	if rsp, err = ln.lmrCmdRsp(&cmd); err != nil {
		return err
	}
	param.SamplingRateTiming = uint32(rsp.payload & MskSamplingRateTiming)

	cmd.payload = RptMaxLanes
	if rsp, err = ln.lmrCmdRsp(&cmd); err != nil {
		return err
	}
	param.MaxLanes = uint32(rsp.payload & MskMaxLanes)

	opt := &pbj.MarshalOptions{
		UseProtoNames:   false,
		UseEnumNumbers:  false,
		EmitUnpopulated: false,
		Multiline:       false,
		Indent:          "",
		AllowPartial:    false,
	}
	data, err := opt.Marshal(param)
	if err != nil {
		log.Errorf("%s: pbj.Marshal(%v) failed: %v", ln.laneRepr(), data, err)
		return err
	}

	m := &ocppb.Measurement{
		Name:           fmt.Sprintf("LN=%02d;Lane-Parameters", ln.laneNumber),
		Value:          structpb.NewStringValue(string(data)),
		HardwareInfoId: ln.rx.hwinfo,
	}
	ln.mStepArti.Artifact = &ocppb.TestStepArtifact_Measurement{Measurement: m}
	outputArtifact(ln.stepArtiOut)

	return nil
}

// prepareMarginTests creates the list of timing and/or voltage tests to run.
func (ln *Lane) prepareMarginTests(msg *strings.Builder) []aspect {
	aspects := make([]aspect, 0, 2)
	param := ln.param

	// Margins timing if specified
	if ln.Tspec != nil {
		aspects = append(aspects, aspect{
			VnotT:     false,
			spec:      ln.Tspec,
			steps:     param.GetNumTimingSteps(),
			maxOffset: float32(param.GetMaxTimingOffset()) / 100.0, // in UI, 50 = 50%UI
			rate:      param.GetSamplingRateTiming(),
			indDir:    param.GetIndLeftRightTiming(),
			dirmask:   TimingDirMask,
		})
	} else {
		msg.WriteString("Timing margining not specified. | ")
	}

	// Margins voltage if supported and specified
	if ln.Vspec != nil {
		if param.GetVoltageSupported() {
			aspects = append(aspects, aspect{
				VnotT:     true,
				spec:      ln.Vspec,
				steps:     param.GetNumVoltageSteps(),
				maxOffset: float32(param.GetMaxVoltageOffset()) / 100.0, // in Volts 50 = 0.5V
				rate:      param.GetSamplingRateVoltage(),
				indDir:    param.GetIndUpDownVoltage(),
				dirmask:   VoltageDirMask,
			})
		} else {
			msg.WriteString("Voltage margining specified but voltage not supported. | ")
			ln.Vspec = nil // Ensure Vspec is nil if not supported
		}
	} else {
		msg.WriteString("Voltage margining not specified. | ")
	}
	return aspects
}

// testAspect executes one test from the list. It calls endTurn after each margin point.
func (ln *Lane) testAspect(t *aspect, msg *strings.Builder, endTurn func()) error {
	if err := validateTestSpec(t.spec); err != nil {
		return err
	}
	if t.spec.StartOffset == nil && t.spec.TargetOffset == nil && t.spec.EyeSize == nil {
		log.Warningf("%s: Test spec is empty, skipping", ln.laneRepr())
		return nil
	}

	ln.calculateDwellTime(t)
	ln.determineMarginRange(t)
	if t.skipEyeSizeMargin {
		fmt.Fprintf(msg, "required eye_size steps %d exceeds max capability %d | ", t.reqSteps, 2*uint64(t.steps))
		if t.VnotT {
			ln.vSkipped = true
		} else {
			ln.tSkipped = true
		}
		return nil
	}
	boundedExp := t.eyeScanMode && t.untilFail && t.spec.GetSearchMode() == lmtpb.LinkMargin_TestSpec_SEARCH_MODE_BOUNDED_EXP
	if boundedExp && !ln.param.GetIndErrorSampler() {
		return fmt.Errorf("%s: SEARCH_MODE_BOUNDED_EXP requires independent error sampler", ln.laneRepr())
	}
	ln.setupLaneValidators(t)
	err := ln.setErrLimit(t, msg)
	if err != nil {
		return err
	}

	margin := func(offset uint16) (*lmtpb.LinkMargin_Lane_MarginPoint, error) {
		mp, err := ln.margin(offset, t)
		endTurn()
		return mp, err
	}
	if t.eyeSizeMode {
		testEyeSize(t, margin, msg)
	} else if boundedExp {
		scanBoundedExp(t, margin, msg)
	} else {
		scanEye(t, margin, msg)
	}

	ln.outputEyeMeasurement(t)
	return nil
}

// setErrLimit sets up the test parameters like error limit and dwell time.
func (ln *Lane) setErrLimit(t *aspect, msg *strings.Builder) error {
	var cmd cmdRsp
	cmd.rec = uint16(ln.rec)
	cmd.usage = UsageModel
	cmd.typ = MarginTypeSet
	errlimit := uint16(t.spec.GetErrorLimit())
	cmd.payload = SetErrorCountLimit | errlimit
	if err := ln.lmrCmdRspEcho(&cmd); err != nil {
		msg.WriteString(err.Error() + " | ")
		return fmt.Errorf("failed to set error count limit: %w", err)
	}

	return nil
}

// calculateDwellTime calculates the samples per second and updates the dwell time in the test spec.
func (ln *Lane) calculateDwellTime(t *aspect) {
	// Assumes max sampling rate if it reads 0, and independent error sampler is
	// not supported or reporting method is count not rate.
	if t.rate == 0 && (!ln.param.GetIndErrorSampler() || !ln.param.GetSampleReportingMethod()) {
		t.rate = 63
	}
	// Calculates minimum dwell time based on bits to be sampled.
	// Refers to PCIe 5.0 spec 8.4.4: SampleCount = 3*log 2 (number of bits)
	t.bitCount = math.Pow(2.0, float64(t.spec.GetSamples())/3.0)
	// Samples per second. t.rate is define as the # of bits checked out of 64 bits, - 1.
	t.sps = (float64(t.rate+1) / 64.0) * ln.speed
	// Expected dwell is bitCount / sps
	t.dwell = time.Duration(t.bitCount / t.sps * float64(time.Second))

	log.V(1).Infof("%s: Sample bit count = %f, SPS = %f, Calculated dwell = %s",
		ln.laneRepr(), t.bitCount, t.sps, t.dwell)

	// If greater dwell is specified, use that.
	if t.spec.Dwell == nil || t.dwell > time.Duration(float64(*t.spec.Dwell)*float64(time.Second)) {
		dwellSeconds := float32(t.dwell.Seconds())
		t.spec.Dwell = &dwellSeconds
		log.V(1).Infof("%s: Using calculated dwell: %f seconds", ln.laneRepr(), dwellSeconds)
	} else {
		t.dwell = time.Duration(float64(*t.spec.Dwell) * float64(time.Second))
		log.V(1).Infof("%s: Using specified dwell: %f seconds", ln.laneRepr(), *t.spec.Dwell)
	}
}

// determineMarginRange sets the starting, target, and step for margining.
func (ln *Lane) determineMarginRange(t *aspect) {
	t.eyeSizeMode = false
	t.targetMode = false
	t.eyeScanMode = false
	t.untilFail = false
	t.errOutOK = false
	t.target = 0
	t.start = 0
	t.step = 1
	t.reqSteps, t.skipEyeSizeMargin = 0, false

	if t.spec.Step != nil {
		t.step = uint16(t.spec.GetStep())
		if t.step == 0 {
			log.Warningf("%s: step cannot be 0, adjusting to 1", ln.laneRepr())
			t.step = 1
		}
	}

	startWithoutTarget := t.spec.TargetOffset == nil && t.spec.StartOffset != nil
	if t.spec.EyeSize != nil {
		reqSteps := requiredSteps(t.spec.GetEyeSize(), t.stepSize(), t.steps)
		t.reqSteps = reqSteps
		if uint64(reqSteps) > 2*uint64(t.steps) || reqSteps > math.MaxUint16 {
			log.Warningf("%s: required eye_size steps %d exceeds max capability %d", ln.laneRepr(), reqSteps, 2*uint64(t.steps))
			ln.Pass = false
			if !startWithoutTarget || t.steps == 0 {
				t.skipEyeSizeMargin = true
				return
			}
		} else if !startWithoutTarget && (t.spec.TargetOffset == nil || uint64(t.spec.GetTargetOffset())*2 < uint64(t.reqSteps)) {
			// eyeSizeMode when the eye size is specified and is greater than the target offset if specified,
			// except StartOffset without TargetOffset.
			t.eyeSizeMode = true
			t.errOutOK = true
			t.start = uint16(t.reqSteps)
			t.target = uint16(t.spec.GetTargetOffset())
			log.V(1).Infof("%s: EyeSizeMode: size=%d steps, target=%d, step=%d", ln.laneRepr(), t.start, t.target, t.step)
			return
		}
	}

	if t.spec.TargetOffset != nil {
		// Set the target max offset to be no greater than the Lane's capability.
		if t.spec.GetTargetOffset() > t.steps {
			log.Warningf("%s: target_offset %d exceeds capability %d, adjusting", ln.laneRepr(), *t.spec.TargetOffset, t.steps)
			*t.spec.TargetOffset = t.steps
		}
		t.target = uint16(t.spec.GetTargetOffset())
		t.targetMode = t.spec.StartOffset == nil
	} else if t.spec.StartOffset != nil {
		// Explore until fail mode
		t.untilFail = true
		t.target = uint16(t.steps)
	}

	if t.spec.StartOffset != nil {
		t.eyeScanMode = true
		t.errOutOK = true
		t.start = uint16(*t.spec.StartOffset)
		// Step, if specified, must be no greater than the target.
		if t.start > t.target {
			log.Warningf("%s: start_offset %d > target_offset %d, adjusting start = target", ln.laneRepr(), t.start, t.target)
			t.start = t.target
		}
	} else {
		t.start = t.target
	}
	log.V(1).Infof("%s: Margin range: start=%d, target=%d, step=%d, untilFail=%v", ln.laneRepr(), t.start, t.target, t.step, t.untilFail)
}

// setupLaneValidators sets up OCP validators for status and BER.
func (ln *Lane) setupLaneValidators(t *aspect) {
	ln.statusVal = &ocppb.Validator{
		Name: "Status Check",
		Type: ocppb.Validator_IN_SET,
	}
	var expectedStatus []any
	if t.errOutOK {
		expectedStatus = []any{
			strings.TrimPrefix(lmtpb.LinkMargin_Lane_MarginPoint_S_MARGINING.String(), "S_"),
			strings.TrimPrefix(lmtpb.LinkMargin_Lane_MarginPoint_S_ERROR_OUT.String(), "S_"),
		}
	} else {
		expectedStatus = []any{
			strings.TrimPrefix(lmtpb.LinkMargin_Lane_MarginPoint_S_MARGINING.String(), "S_"),
		}
	}
	lv, _ := structpb.NewList(expectedStatus)
	ln.statusVal.Value = structpb.NewListValue(lv)

	// BER threshold is calculated as the error_limit / (dwell_time * sample_rate).
	// Additional 0.5 is added to the error_limit to avoid false failure
	// when the actual error count is the same as the error_limit,
	// while the berThresh is text-truncated in meltan artifact.
	errlimit := uint16(t.spec.GetErrorLimit())
	t.berThresh = (float64(errlimit) + 0.5) / (float64(*t.spec.Dwell) * t.sps)
	ln.berVal = &ocppb.Validator{
		Name:  "Max BER Check",
		Type:  ocppb.Validator_LESS_THAN_OR_EQUAL,
		Value: structpb.NewNumberValue(t.berThresh),
	}
}

// marginFunc margins a lane at an offset, which includes the direction bit.
type marginFunc func(offset uint16) (*lmtpb.LinkMargin_Lane_MarginPoint, error)

// marginAt margins at the offset, appends any error to msg, and reports whether the point passes.
func marginAt(margin marginFunc, offset uint16, msg *strings.Builder) (*lmtpb.LinkMargin_Lane_MarginPoint, bool) {
	mp, err := margin(offset)
	if err != nil {
		msg.WriteString(err.Error() + " | ")
	}
	return mp, mp.GetStatus() == lmtpb.LinkMargin_Lane_MarginPoint_S_MARGINING
}

// record stores mp as the passing or failing point on the side (pos or neg), overwriting any
// previous one. Kept for testEyeSize so a 3rd-pass re-probe updates corners consistently.
func (t *aspect) record(side int, mp *lmtpb.LinkMargin_Lane_MarginPoint, passed bool) {
	pf := fail
	if passed {
		pf = pass
	}
	t.mp[side][pf] = mp
}

// recordEyeScan retains the highest-step passing point (>=) and lowest-step failing point (<=)
// on side, supporting both linear and non-monotonic eye scans.
func (t *aspect) recordEyeScan(side int, mp *lmtpb.LinkMargin_Lane_MarginPoint, passed bool) {
	if passed {
		if t.mp[side][pass] == nil || mp.GetSteps() >= t.mp[side][pass].GetSteps() {
			t.mp[side][pass] = mp
		}
		return
	}
	if t.mp[side][fail] == nil || mp.GetSteps() <= t.mp[side][fail].GetSteps() {
		t.mp[side][fail] = mp
	}
}

// isValidScanStatus reports whether status is a normal pass or error-out margining outcome.
func isValidScanStatus(status lmtpb.LinkMargin_Lane_MarginPoint_StatusEnum) bool {
	return status == lmtpb.LinkMargin_Lane_MarginPoint_S_MARGINING ||
		status == lmtpb.LinkMargin_Lane_MarginPoint_S_ERROR_OUT
}

// buildBoundedExpGrids returns the start-anchored outward grid [start, ..., target] and
// ascending inward grid [0, ..., start-step] for bounded exponential eye exploration.
func buildBoundedExpGrids(start, target, step uint16) (outward, inward []uint16) {
	for off := start; ; {
		outward = append(outward, off)
		if off >= target {
			break
		}
		off = uint16(min(uint32(off)+uint32(step), uint32(target)))
	}
	for off := start; off > 0; {
		off -= min(off, step)
		inward = append(inward, off)
	}
	slices.Reverse(inward)
	return outward, inward
}

// scanBoundedExp explores pass/fail boundaries with a capped exponential outward gallop
// (falling back to inward binary search if start fails) and binary refinement.
func scanBoundedExp(t *aspect, margin marginFunc, msg *strings.Builder) {
	step := max(uint16(1), t.step)
	outward, inward := buildBoundedExpGrids(t.start, t.target, step)
	// Cap jump size at 8 physical steps and 1/8 of the outward grid.
	capGrid := max(1, min(8/int(step), len(outward)/8))

	scanBoundedExpSide(t, margin, pos, outward, inward, capGrid, msg)
	if t.indDir {
		scanBoundedExpSide(t, margin, neg, outward, inward, capGrid, msg)
	}
}

func scanBoundedExpSide(t *aspect, margin marginFunc, side int, outward, inward []uint16, capGrid int, msg *strings.Builder) {
	var dir uint16
	if side == neg {
		dir = t.dirmask
	}
	probe := func(steps uint16) (*lmtpb.LinkMargin_Lane_MarginPoint, bool, bool) {
		mp, passed := marginAt(margin, steps|dir, msg)
		t.recordEyeScan(side, mp, passed)
		if !t.indDir {
			t.recordEyeScan(neg, mp, passed)
		}
		return mp, passed, isValidScanStatus(mp.GetStatus())
	}
	binaryRefine := func(grid []uint16) {
		for lo, hi := 0, len(grid)-1; lo <= hi; {
			mid := lo + (hi-lo)/2
			_, midPass, midValid := probe(grid[mid])
			if !midValid {
				return
			}
			if midPass {
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
	}

	// Step 1: Probe start offset; if it fails, binary search inward to 0.
	_, startPass, startValid := probe(outward[0])
	if !startValid {
		return
	}
	if !startPass {
		binaryRefine(inward)
		return
	}

	// Step 2: Gallop outward with capped doubling, braking to 1 on non-zero errors.
	lastPassIdx, firstFailIdx, curStep := 0, -1, 1
	for lastPassIdx < len(outward)-1 {
		nextIdx := min(len(outward)-1, lastPassIdx+curStep)
		mp, nextPass, nextValid := probe(outward[nextIdx])
		if !nextValid {
			return
		}
		if !nextPass {
			firstFailIdx = nextIdx
			break
		}
		lastPassIdx = nextIdx
		if mp.GetErrorCount() > 0 {
			curStep = 1
		} else {
			curStep = min(capGrid, curStep*2)
		}
	}

	// Step 3: Binary-refine the first failing outward bracket.
	if firstFailIdx >= 0 {
		binaryRefine(outward[lastPassIdx+1 : firstFailIdx])
	}
}

// scanEye iterates through margin offsets to find the pass/fail boundaries.
func scanEye(t *aspect, margin marginFunc, msg *strings.Builder) {
	for offset := t.start; ; {
		// Steps until either target offset is reached or neither side is passing
		passPos := false
		var mp *lmtpb.LinkMargin_Lane_MarginPoint

		// Too many errors causes link recoveries, so stop further offsets once failed.
		// Theoretically, IndErrorSampler avoids it. However, it's not true on some retimer devices.
		if t.mp[pos][fail] == nil {
			mp, passPos = marginAt(margin, offset, msg)
			t.recordEyeScan(pos, mp, passPos)
		}

		passNeg := passPos
		if t.mp[neg][fail] == nil { // if not yet found a fail point, store the point
			if t.indDir { // if independent left/right or up/down, tests the negative side.
				mp, passNeg = marginAt(margin, offset|t.dirmask, msg)
			}
			t.recordEyeScan(neg, mp, passNeg)
		}

		if offset >= t.target || (t.untilFail && !passPos && !passNeg) {
			break
		}
		offset += t.step
		// Makes sure target is margined in the end.
		if offset > t.target {
			offset = t.target
		}
	}
}

// testEyeSize checks if the eye size meets the spec even if it's off-centered.
// Under the eye size mode, t.start is the required eye size in steps.
func testEyeSize(t *aspect, margin marginFunc, msg *strings.Builder) {
	offset := t.start - t.start/2 // Start from positive half of the eye size rounding up.

	// If independent left/right or up/down not supported, the test is done, as no off-centeredness.
	if !t.indDir {
		mp, passed := marginAt(margin, offset, msg)
		t.record(pos, mp, passed)
		t.record(neg, mp, passed)
		return
	}

	offset, passPos := scanInwards(t, margin, pos, offset, msg)
	// Even when the positive target fails, still get some measurement on the negative side, even
	// though the eye size check already failed. Start from eye_size - positive passing offset.
	offset, passNeg := scanInwards(t, margin, neg, t.start-offset, msg)

	// If positive scan never fails, and the negative scan is smaller the eye_size/2,
	// the eye center may be more positive. Redo the positive scan starting from bigger offset.
	if passPos && passNeg && t.mp[pos][fail] == nil && t.mp[neg][fail] != nil {
		scanInwards(t, margin, pos, t.start-offset, msg)
	}
}

// scanInwards margins one side of the eye from offset down towards t.target, until a point passes
// or the target is margined. It records the passing point or the smallest failing point, and
// returns the last margined offset and whether it passed.
func scanInwards(t *aspect, margin marginFunc, side int, offset uint16, msg *strings.Builder) (uint16, bool) {
	if t.steps > 0 && uint32(offset) > t.steps {
		offset = uint16(t.steps)
	}
	var dir uint16
	if side == neg {
		dir = t.dirmask
	}
	for {
		mp, passed := marginAt(margin, offset|dir, msg)
		t.record(side, mp, passed)
		if passed || offset <= t.target {
			return offset, passed
		}
		if offset < t.target+t.step {
			offset = t.target // when all failing, always test the target offset.
		} else {
			offset -= t.step
		}
	}
}

// outputEyeMeasurement processes margin results, printing to console and generating OCP artifacts.
func (ln *Lane) outputEyeMeasurement(t *aspect) {
	m := &ocppb.Measurement{HardwareInfoId: ln.rx.hwinfo}
	ln.mStepArti.Artifact = &ocppb.TestStepArtifact_Measurement{Measurement: m}

	vt := 1
	if t.VnotT {
		vt = 0
	}

	MeasDir := [2][2]string{
		{"TOP", "BOT"},
		{"RIGHT", "LEFT"},
	}
	MeasUnit := [2]string{"V", "UI"}
	MeasPF := [2]string{"MAX-PASSING", "MIN-FAILING"}

	for pn := pos; pn <= neg; pn++ { // 0: Pos, 1: Neg
		for pf := pass; pf <= fail; pf++ {
			mp := t.mp[pn][pf]
			if mp == nil {
				continue
			}

			name := fmt.Sprintf("EYE CORNER %s %-5s", MeasPF[pf], MeasDir[vt][pn])
			mp.Info = &name

			var value float64
			if t.VnotT {
				value = float64(mp.GetVoltage())
			} else {
				value = float64(mp.GetPercentUi())
			}
			fmt.Println(ln.rx.hwinfo, ";LN=", ln.laneNumber, ";", name, ":", value, MeasUnit[vt], ";Step=", mp.GetSteps())

			if t.eyeScanMode {
				m.Name = fmt.Sprintf("LN=%02d;%s-%s-%s", ln.laneNumber, MeasPF[pf], MeasUnit[vt], MeasDir[vt][pn])
				m.Unit = fmt.Sprintf("Unit=%s;BER=%.2E", MeasUnit[vt], t.berThresh)
				m.Value = structpb.NewNumberValue(value)
				m.Validators = nil // Clear validators from any previous artifact.
				outputArtifact(ln.stepArtiOut)
			}
		}
	}

	if t.eyeScanMode || t.eyeSizeMode {
		ln.outputEyeSizeArtifact(m, t)
	}
}

// outputEyeSizeArtifact streams an OCP artifact for the total eye width or height.
func (ln *Lane) outputEyeSizeArtifact(m *ocppb.Measurement, t *aspect) {
	posPass, negPass := t.mp[pos][pass], t.mp[neg][pass]
	totalSteps := posPass.GetSteps() + negPass.GetSteps()

	totalSize := float32(float64(totalSteps) * t.stepSize())
	sizeField := &ln.eyeWidth
	eyeName, unit := "Eye-Width", "UI"
	if t.VnotT {
		sizeField = &ln.eyeHeight
		eyeName, unit = "Eye-Height", "V"
	}
	*sizeField = totalSize

	m.Name = fmt.Sprintf("LN=%02d;%s", ln.laneNumber, eyeName)
	m.Unit = fmt.Sprintf("Unit=%s;BER=%.2E", unit, t.berThresh)
	m.Value = structpb.NewNumberValue(float64(totalSize))

	if t.spec.EyeSize == nil {
		outputArtifact(ln.stepArtiOut)
		return
	}
	hasValidEye := totalSteps > 0 || (posPass != nil && negPass != nil)
	if !hasValidEye || totalSteps < t.reqSteps {
		ln.Pass = false
	}
	thresh := float64(t.spec.GetEyeSize())
	if step := t.stepSize(); step > 0 && uint64(t.reqSteps) <= 2*uint64(t.steps) {
		thresh = min(thresh, float64(float32(float64(t.reqSteps)*step)))
	}
	// When !hasValidEye && reqSteps == 0, ln.Pass = false still emits Diagnosis_FAIL.
	m.Validators = []*ocppb.Validator{{
		Name:  "Eye Size Check",
		Type:  ocppb.Validator_GREATER_THAN_OR_EQUAL,
		Value: structpb.NewNumberValue(thresh),
	}}
	outputArtifact(ln.stepArtiOut)
}
