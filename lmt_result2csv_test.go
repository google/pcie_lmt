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
	"encoding/csv"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"
	lmtpb "lmt_go.proto"
)

func runConvertToCSV(t *testing.T, testProto *lmtpb.LinkMarginTest) [][]string {
	t.Helper()
	oldLMTS := lmts
	t.Cleanup(func() { lmts = oldLMTS })
	lmts = testProto

	csvPath := filepath.Join(t.TempDir(), "result.csv")
	ConvertToCsv(csvPath)

	f, err := os.Open(csvPath)
	if err != nil {
		t.Fatalf("os.Open(%q) failed: %v", csvPath, err)
	}
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatalf("csv.NewReader(%q).ReadAll() failed: %v", csvPath, err)
	}
	return rows
}

func testMP(dir lmtpb.LinkMargin_Lane_MarginPoint_DirectionEnum, steps uint32, status lmtpb.LinkMargin_Lane_MarginPoint_StatusEnum, errCnt uint32, voltage bool, info string) *lmtpb.LinkMargin_Lane_MarginPoint {
	mp := &lmtpb.LinkMargin_Lane_MarginPoint{Direction: dir, Steps: steps, Status: status, ErrorCount: errCnt}
	if voltage {
		mp.Voltage = proto.Float32(0)
	} else {
		mp.PercentUi = proto.Float32(0)
	}
	if info != "" {
		mp.Info = proto.String(info)
	}
	return mp
}

func testCSVParams() *lmtpb.LinkMargin_Lane_Parameters {
	return &lmtpb.LinkMargin_Lane_Parameters{NumTimingSteps: 10, MaxTimingOffset: 50, NumVoltageSteps: 10, MaxVoltageOffset: 50}
}

func TestConvertToCSVCornerExtraction(t *testing.T) {
	pass := lmtpb.LinkMargin_Lane_MarginPoint_S_MARGINING
	fail := lmtpb.LinkMargin_Lane_MarginPoint_S_ERROR_OUT
	ln := &lmtpb.LinkMargin_Lane{
		LaneNumber:    0,
		Receiver:      lmtpb.LinkMargin_R_USP_F6,
		LaneParameter: testCSVParams(),
		TimingMargins: []*lmtpb.LinkMargin_Lane_MarginPoint{
			testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_LEFT, 4, pass, 0, false, "EYE CORNER MAX-PASSING LEFT "),
			testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_LEFT, 5, fail, 4, false, "EYE CORNER MIN-FAILING LEFT "),
			testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_RIGHT, 6, pass, 0, false, "EYE CORNER MAX-PASSING RIGHT"),
			testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_RIGHT, 7, fail, 4, false, "EYE CORNER MIN-FAILING RIGHT"),
		},
		VoltageMargins: []*lmtpb.LinkMargin_Lane_MarginPoint{
			testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_UP, 3, pass, 0, true, "EYE CORNER MAX-PASSING TOP  "),
			testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_UP, 4, fail, 4, true, "EYE CORNER MIN-FAILING TOP  "),
			testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_DOWN, 2, pass, 0, true, "EYE CORNER MAX-PASSING BOT  "),
			testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_DOWN, 3, fail, 4, true, "EYE CORNER MIN-FAILING BOT  "),
		},
	}
	rows := runConvertToCSV(t, &lmtpb.LinkMarginTest{
		LinkMargin: []*lmtpb.LinkMargin{{UspBdf: proto.String("0000:17:00.0"), ReceiverLanes: []*lmtpb.LinkMargin_Lane{ln}}},
	})
	if len(rows) != 11 {
		t.Fatalf("ConvertToCsv() wrote %d rows, want 11: %v", len(rows), rows)
	}
	gotCorners := make([]string, 0, 8)
	for _, r := range rows[2:10] {
		gotCorners = append(gotCorners, r[13])
	}
	if want := []string{"D", "L", "A", "H", "W", "K", "S", "J"}; !slices.Equal(gotCorners, want) {
		t.Errorf("corner labels = %v, want %v", gotCorners, want)
	}
	eyeRow := rows[10]
	if eyeRow[13] != "eye corners" {
		t.Errorf("summary row corner = %q, want %q", eyeRow[13], "eye corners")
	}
	if got, want := eyeRow[14:18], []string{"-0.200000", "0.300000", "-0.100000", "0.150000"}; !slices.Equal(got, want) {
		t.Errorf("eye summary [Left, Right, Bottom, Top] = %v, want %v", got, want)
	}
}

func TestConvertToCSVDoesNotMutateBackingSlice(t *testing.T) {
	pass := lmtpb.LinkMargin_Lane_MarginPoint_S_MARGINING
	sentinel := testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_RIGHT, 99, pass, 0, false, "")
	backing := make([]*lmtpb.LinkMargin_Lane_MarginPoint, 2, 4)
	backing[0] = testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_RIGHT, 2, pass, 0, false, "")
	backing[1] = sentinel
	ln := &lmtpb.LinkMargin_Lane{
		LaneNumber:     0,
		Receiver:       lmtpb.LinkMargin_R_DSP_A1,
		LaneParameter:  testCSVParams(),
		TimingMargins:  backing[:1],
		VoltageMargins: []*lmtpb.LinkMargin_Lane_MarginPoint{testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_UP, 3, pass, 0, true, "")},
	}
	rows := runConvertToCSV(t, &lmtpb.LinkMarginTest{
		LinkMargin: []*lmtpb.LinkMargin{{UspBdf: proto.String("0000:17:00.0"), ReceiverLanes: []*lmtpb.LinkMargin_Lane{ln}}},
	})
	if len(rows) != 4 {
		t.Fatalf("ConvertToCsv() wrote %d rows, want 4", len(rows))
	}
	if backing[1] != sentinel {
		t.Errorf("ConvertToCsv() mutated TimingMargins backing slot 1: got %v, want sentinel %v", backing[1], sentinel)
	}
}

func TestConvertToCSVEmptyAndErrorEdgeCases(t *testing.T) {
	t.Run("empty LinkMarginTest", func(t *testing.T) {
		if rows := runConvertToCSV(t, &lmtpb.LinkMarginTest{}); len(rows) != 1 || rows[0][0] != "BDF" {
			t.Errorf("empty test rows = %v, want header row only", rows)
		}
	})
	t.Run("empty ReceiverLanes slice", func(t *testing.T) {
		rows := runConvertToCSV(t, &lmtpb.LinkMarginTest{
			LinkMargin: []*lmtpb.LinkMargin{{UspBdf: proto.String("0000:17:00.0"), ReceiverLanes: []*lmtpb.LinkMargin_Lane{}}},
		})
		if len(rows) != 1 {
			t.Errorf("empty ReceiverLanes rows = %d, want 1", len(rows))
		}
	})
	t.Run("non-independent, unknown, and missing-offset points omit blank eye summary row", func(t *testing.T) {
		pass, fail := lmtpb.LinkMargin_Lane_MarginPoint_S_MARGINING, lmtpb.LinkMargin_Lane_MarginPoint_S_ERROR_OUT
		noOffset := testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_LEFT, 2, pass, 0, false, "EYE CORNER MAX-PASSING LEFT ")
		noOffset.PercentUi = nil
		rows := runConvertToCSV(t, &lmtpb.LinkMarginTest{
			LinkMargin: []*lmtpb.LinkMargin{{UspBdf: proto.String("0000:17:00.0"), ReceiverLanes: []*lmtpb.LinkMargin_Lane{{
				LaneNumber: 0, Receiver: lmtpb.LinkMargin_R_DSP_A1, LaneParameter: testCSVParams(),
				TimingMargins: []*lmtpb.LinkMargin_Lane_MarginPoint{
					testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_UNKNOWN, 1, pass, 0, false, "EYE CORNER MAX-PASSING LEFT "),
					noOffset,
					testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_LR, 4, pass, 0, false, "EYE CORNER MAX-PASSING LEFT "),
					testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_LR, 5, fail, 4, false, "EYE CORNER MIN-FAILING LEFT "),
				},
				VoltageMargins: []*lmtpb.LinkMargin_Lane_MarginPoint{
					testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_UD, 3, pass, 0, true, "EYE CORNER MAX-PASSING BOT  "),
					testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_UD, 4, fail, 4, true, "EYE CORNER MIN-FAILING BOT  "),
				},
			}}}},
		})
		if len(rows) != 8 {
			t.Fatalf("rows = %d, want 8 (no eye summary row): %v", len(rows), rows)
		}
		got := []string{rows[2][13], rows[3][13], rows[4][13], rows[5][13], rows[6][13], rows[7][13]}
		if want := []string{"", "A", "", "", "", ""}; !slices.Equal(got, want) {
			t.Errorf("corner labels = %v, want %v", got, want)
		}
	})
	t.Run("mixed D_LR and D_UP keeps only independent corner in summary", func(t *testing.T) {
		pass := lmtpb.LinkMargin_Lane_MarginPoint_S_MARGINING
		rows := runConvertToCSV(t, &lmtpb.LinkMarginTest{
			LinkMargin: []*lmtpb.LinkMargin{{UspBdf: proto.String("0000:17:00.0"), ReceiverLanes: []*lmtpb.LinkMargin_Lane{{
				LaneNumber: 0, Receiver: lmtpb.LinkMargin_R_DSP_A1, LaneParameter: testCSVParams(),
				TimingMargins:  []*lmtpb.LinkMargin_Lane_MarginPoint{testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_LR, 4, pass, 0, false, "EYE CORNER MAX-PASSING LEFT ")},
				VoltageMargins: []*lmtpb.LinkMargin_Lane_MarginPoint{testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_UP, 3, pass, 0, true, "EYE CORNER MAX-PASSING TOP  ")},
			}}}},
		})
		if len(rows) != 5 || !slices.Equal(rows[4][13:18], []string{"eye corners", "", "", "", "0.150000"}) {
			t.Fatalf("rows = %v, want 5 rows ending with [eye corners, \"\", \"\", \"\", 0.150000]", rows)
		}
	})
	t.Run("error points without MAX-PASSING omit eye summary row", func(t *testing.T) {
		mpZero := testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_RIGHT, 1, lmtpb.LinkMargin_Lane_MarginPoint_S_MARGINING, 0, false, "")
		mpZero.SampleCount = proto.Uint32(30)
		mpErr := testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_RIGHT, 2, lmtpb.LinkMargin_Lane_MarginPoint_S_ERROR_OUT, 4, false, "EYE CORNER MIN-FAILING RIGHT")
		mpErr.SampleCount = proto.Uint32(30)
		rows := runConvertToCSV(t, &lmtpb.LinkMarginTest{
			LinkMargin: []*lmtpb.LinkMargin{{
				UspBdf: proto.String("0000:17:00.0"),
				ReceiverLanes: []*lmtpb.LinkMargin_Lane{{
					LaneNumber: 0, Receiver: lmtpb.LinkMargin_R_DSP_A1, LaneParameter: testCSVParams(),
					TimingMargins: []*lmtpb.LinkMargin_Lane_MarginPoint{mpZero, mpErr},
				}},
			}},
		})
		if len(rows) != 4 {
			t.Fatalf("rows = %d, want 4: %v", len(rows), rows)
		}
		if rows[2][7] != "30" || rows[2][8] != "0" {
			t.Errorf("zero-error row (Samples, Log10BER) = (%q, %q), want (\"30\", \"0\")", rows[2][7], rows[2][8])
		}
		if rows[3][7] != "30" || rows[3][8] == "" || rows[3][13] != "L" {
			t.Errorf("error row (Samples, Log10BER, Corner) = (%q, %q, %q), want (\"30\", non-empty, \"L\")", rows[3][7], rows[3][8], rows[3][13])
		}
	})
}

func TestConvertToCSVSortsByDirectionAndSteps(t *testing.T) {
	pass := lmtpb.LinkMargin_Lane_MarginPoint_S_MARGINING
	timingIn := []*lmtpb.LinkMargin_Lane_MarginPoint{
		testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_LEFT, 5, pass, 0, false, ""),
		testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_RIGHT, 8, pass, 0, false, ""),
		testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_RIGHT, 2, pass, 1, false, ""),
		testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_LEFT, 1, pass, 0, false, ""),
		testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_RIGHT, 2, pass, 3, false, ""),
		testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_RIGHT, 4, pass, 0, false, ""),
	}
	voltageIn := []*lmtpb.LinkMargin_Lane_MarginPoint{
		testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_DOWN, 6, pass, 0, true, ""),
		testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_UP, 9, pass, 0, true, ""),
		testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_UP, 3, pass, 0, true, ""),
		testMP(lmtpb.LinkMargin_Lane_MarginPoint_D_DOWN, 2, pass, 0, true, ""),
	}
	timingOrig := slices.Clone(timingIn)
	voltageOrig := slices.Clone(voltageIn)

	ln := &lmtpb.LinkMargin_Lane{
		LaneNumber:     0,
		Receiver:       lmtpb.LinkMargin_R_DSP_A1,
		LaneParameter:  testCSVParams(),
		TimingMargins:  timingIn,
		VoltageMargins: voltageIn,
	}
	rows := runConvertToCSV(t, &lmtpb.LinkMarginTest{
		LinkMargin: []*lmtpb.LinkMargin{{UspBdf: proto.String("0000:17:00.0"), ReceiverLanes: []*lmtpb.LinkMargin_Lane{ln}}},
	})
	if len(rows) != 12 {
		t.Fatalf("ConvertToCsv() wrote %d rows, want 12", len(rows))
	}
	gotOrder := make([]string, 0, 10)
	for _, r := range rows[2:12] {
		gotOrder = append(gotOrder, r[3]+":"+r[4]+":"+r[6])
	}
	wantOrder := []string{
		"D_RIGHT:2:1", "D_RIGHT:2:3", "D_RIGHT:4:0", "D_RIGHT:8:0",
		"D_LEFT:1:0", "D_LEFT:5:0",
		"D_UP:3:0", "D_UP:9:0",
		"D_DOWN:2:0", "D_DOWN:6:0",
	}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Errorf("CSV (Direction:Steps:Errors) order = %v, want %v", gotOrder, wantOrder)
	}
	if !slices.Equal(ln.TimingMargins, timingOrig) || !slices.Equal(ln.VoltageMargins, voltageOrig) {
		t.Errorf("ConvertToCsv() mutated input proto slice ordering")
	}
}
