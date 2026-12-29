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

package linktrain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
	ocppb "ocpdiag/results_go_proto"

	pb "ltt_go.proto"
	pci "pciutils"
)

func TestFilterFields(t *testing.T) {
	fields := []*pb.LinkTrain_PciConfigField{
		{Name: "field1", State: pb.LinkTrain_PciConfigField_S_CHECK},
		{Name: "field2", State: pb.LinkTrain_PciConfigField_S_LOG},
		{Name: "field3", State: pb.LinkTrain_PciConfigField_S_CHECK},
		{Name: "field4", State: pb.LinkTrain_PciConfigField_S_RECOVER},
	}
	testCases := []struct {
		name  string
		state pb.LinkTrain_PciConfigField_StateEnum
		want  []*pb.LinkTrain_PciConfigField
	}{
		{
			name:  "filter for check",
			state: pb.LinkTrain_PciConfigField_S_CHECK,
			want: []*pb.LinkTrain_PciConfigField{
				{Name: "field1", State: pb.LinkTrain_PciConfigField_S_CHECK},
				{Name: "field3", State: pb.LinkTrain_PciConfigField_S_CHECK},
			},
		},
		{
			name:  "filter for log",
			state: pb.LinkTrain_PciConfigField_S_LOG,
			want: []*pb.LinkTrain_PciConfigField{
				{Name: "field2", State: pb.LinkTrain_PciConfigField_S_LOG},
			},
		},
		{
			name:  "filter for recover",
			state: pb.LinkTrain_PciConfigField_S_RECOVER,
			want: []*pb.LinkTrain_PciConfigField{
				{Name: "field4", State: pb.LinkTrain_PciConfigField_S_RECOVER},
			},
		},
		{
			name:  "filter for pass",
			state: pb.LinkTrain_PciConfigField_S_PASS,
			want:  []*pb.LinkTrain_PciConfigField{},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := filterFields(fields, tc.state)
			if diff := cmp.Diff(tc.want, got, protocmp.Transform()); diff != "" {
				t.Errorf("filterFields(%v, %v) returned diff (-want +got):\n%s", fields, tc.state, diff)
			}
		})
	}
}

func TestReadLinkTrainProto(t *testing.T) {
	content := `
iterations: 10
training_wait_ms: 100
link_target: {
	usp_vendor_id: 0x1ae0
	usp_device_ids: 0x0060
	usp_bdfs: ["0000:1a:00.0", "0000:39:00.0", "0000:58:00.0", "0000:77:00.0"]
}
field: {
	name: "LnkSta"
	addr: 0x1a2
	size: UINT16
	mask: 0x000f
	expected: 4
	state: S_CHECK
}
`
	dir := t.TempDir()
	fn := filepath.Join(dir, "test.pbtxt")
	if err := os.WriteFile(fn, []byte(content), 0644); err != nil {
		t.Fatalf("Failed to write test file: %v", err)
	}
	want := &pb.LinkTrain{
		Iterations:     10,
		TrainingWaitMs: 100,
		LinkTarget: &pb.PcieLinkTarget{
			UspVendorId:  proto.Uint32(0x1ae0),
			UspDeviceIds: []uint32{0x0060},
			UspBdfs:      []string{"0000:1a:00.0", "0000:39:00.0", "0000:58:00.0", "0000:77:00.0"},
		},
		Field: []*pb.LinkTrain_PciConfigField{
			{
				Name:     "LnkSta",
				Addr:     0x1a2,
				Size:     pb.LinkTrain_PciConfigField_UINT16,
				Mask:     0x000f,
				Expected: proto.Uint32(4),
				State:    pb.LinkTrain_PciConfigField_S_CHECK,
			},
		},
	}
	got, err := ReadLinkTrainProto(fn)
	if err != nil {
		t.Errorf("ReadLinkTrainProto(%q) failed: %v", fn, err)
	}
	if diff := cmp.Diff(want, got, protocmp.Transform()); diff != "" {
		t.Errorf("ReadLinkTrainProto(%q) returned diff (-want +got):\n%s", fn, diff)
	}
}

func TestReadLinkTrainProtoErrors(t *testing.T) {
	t.Run("FileNotFound", func(t *testing.T) {
		_, err := ReadLinkTrainProto(filepath.Join(t.TempDir(), "nonexistent.pbtxt"))
		if err == nil {
			t.Errorf("ReadLinkTrainProto() for nonexistent file succeeded, want error")
		}
	})

	t.Run("MalformedContent", func(t *testing.T) {
		content := `iterations: 10a` // malformed pbtxt
		dir := t.TempDir()
		fn := filepath.Join(dir, "malformed.pbtxt")
		if err := os.WriteFile(fn, []byte(content), 0644); err != nil {
			t.Fatalf("Failed to write test file: %v", err)
		}
		_, err := ReadLinkTrainProto(fn)
		if err == nil {
			t.Errorf("ReadLinkTrainProto(%q) succeeded with malformed content, want error", fn)
		}
	})

	// The removed link filters must fail to parse rather than be silently
	// dropped, which could select more links.
	for field, content := range map[string]string{
		"vendor_id":     `vendor_id: 0x1ae0`,
		"device_id":     `device_id: 0x0075`,
		"bdf":           `bdf: "0000:16:00.0"`,
		"usp_device_id": `link_target: { usp_device_id: 0x0075 }`,
		"dsp_device_id": `link_target: { dsp_device_id: 0x352a }`,
	} {
		t.Run("RemovedField_"+field, func(t *testing.T) {
			fn := filepath.Join(t.TempDir(), "legacy.pbtxt")
			if err := os.WriteFile(fn, []byte(content), 0644); err != nil {
				t.Fatalf("Failed to write test file: %v", err)
			}
			if got, err := ReadLinkTrainProto(fn); err == nil {
				t.Errorf("ReadLinkTrainProto() with %q = %v, want error", content, got)
			}
		})
	}
}

func TestWriteResultPbtxt(t *testing.T) {
	Lts = []*Linktest{
		{
			Cfg: &pb.LinkTrain{
				UspBdf: proto.String("0000:01:00.0"),
				DspBdf: proto.String("0000:02:00.0"),
			},
		},
		{
			Cfg: &pb.LinkTrain{
				UspBdf: proto.String("0000:03:00.0"),
				DspBdf: proto.String("0000:04:00.0"),
			},
		},
	}
	dir := t.TempDir()
	outfn := filepath.Join(dir, "output.pbtxt")
	err := WriteResultPbtxt(outfn)
	if err != nil {
		t.Errorf("WriteResultPbtxt(%q) failed: %v", outfn, err)
	}
	data, err := os.ReadFile(outfn)
	if err != nil {
		t.Fatalf("Failed to read output file: %v", err)
	}
	got := &pb.LinkTrainTests{}
	if err := prototext.Unmarshal(data, got); err != nil {
		t.Fatalf("Failed to unmarshal output file: %v", err)
	}
	want := &pb.LinkTrainTests{
		LinkTrain: []*pb.LinkTrain{
			{
				UspBdf: proto.String("0000:01:00.0"),
				DspBdf: proto.String("0000:02:00.0"),
			},
			{
				UspBdf: proto.String("0000:03:00.0"),
				DspBdf: proto.String("0000:04:00.0"),
			},
		},
	}
	if diff := cmp.Diff(want, got, protocmp.Transform()); diff != "" {
		t.Errorf("WriteResultPbtxt(%q) produced diff (-want +got):\n%s", outfn, diff)
	}
}

func TestWriteResultPbtxtErrors(t *testing.T) {
	t.Run("write to invalid path", func(t *testing.T) {
		Lts = []*Linktest{}
		err := WriteResultPbtxt("/no/such/dir/output.pbtxt")
		if err == nil {
			t.Errorf("WriteResultPbtxt() with bad path succeeded, want error")
		}
	})

	t.Run("marshal error", func(t *testing.T) {
		Lts = []*Linktest{
			{
				Cfg: &pb.LinkTrain{
					UspBdf: proto.String(string([]byte{0xff, 0xfe, 0xfd})),
				},
			},
		}
		dir := t.TempDir()
		outfn := filepath.Join(dir, "output.pbtxt")
		err := WriteResultPbtxt(outfn)
		if err == nil {
			t.Errorf("WriteResultPbtxt() with data that causes marshal error succeeded, want error")
		}
	})
}

func TestOcpInit(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("Failed to create pipe: %v", err)
	}
	defer r.Close()
	defer w.Close()

	OcpInit(w, "test_name", "1.0", "test_cmd")
	if ocpPipe != w {
		t.Errorf("OcpInit() failed to set ocpPipe")
	}
	if testRunStart.GetName() != "test_name" || testRunStart.GetVersion() != "1.0" || testRunStart.GetCommandLine() != "test_cmd" {
		t.Errorf("OcpInit() failed to set testRunStart: got %v", testRunStart)
	}
	if seqNum.Load() != 0 {
		t.Errorf("OcpInit() failed to reset seqNum: got %d", seqNum.Load())
	}
}

func TestOutputArtifact(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("Failed to create pipe: %v", err)
	}

	OcpInit(w, "test_name", "1.0", "test_cmd")
	artiOut := &ocppb.OutputArtifact{
		Artifact: &ocppb.OutputArtifact_SchemaVersion{SchemaVersion: &ocppb.SchemaVersion{Major: 1, Minor: 2}},
	}

	done := make(chan struct{})
	var readData []byte
	var readErr error
	go func() {
		readData, readErr = io.ReadAll(r)
		close(done)
	}()

	outputArtifact(artiOut)
	w.Close() // Close writer to unblock ReadAll

	<-done
	r.Close()

	if readErr != nil {
		t.Fatalf("Failed to read from pipe: %v", readErr)
	}
	if len(readData) == 0 {
		t.Errorf("outputArtifact() wrote no data")
	}
	if !strings.Contains(string(readData), `"schemaVersion"`) {
		t.Errorf("outputArtifact() didn't write expected data: %s", string(readData))
	}
	if artiOut.SequenceNumber != 1 {
		t.Errorf("outputArtifact() failed to set sequence number: got %d, want 1", artiOut.SequenceNumber)
	}
}

func TestLinkTrainNoPciDevices(t *testing.T) {
	oldPciScanDevices := pciScanDevices
	pciScanDevices = func() pci.Dev { return pci.Dev{} }
	defer func() { pciScanDevices = oldPciScanDevices }()
	_, err := LinkTrain(&pb.LinkTrain{LinkTarget: &pb.PcieLinkTarget{AllLinks: proto.Bool(true)}})
	if err == nil || err.Error() != "no pcie devices found" {
		t.Errorf("LinkTrain() with no pci devices returned %v, want error 'no pcie devices found'", err)
	}
}

func TestLinkTrainNoLinksFound(t *testing.T) {
	cfg := &pb.LinkTrain{
		LinkTarget: &pb.PcieLinkTarget{
			UspVendorId:  proto.Uint32(0xffff),
			UspDeviceIds: []uint32{0xffff},
		},
	}
	_, err := LinkTrain(cfg)
	if err == nil || err.Error() != "no downstream device matches the proto spec" {
		// If error is "no pcie devices found", it means test couldn't work because no devices were scanned.
		if err != nil && err.Error() == "no pcie devices found" {
			t.Skipf("Skipping test: pci.ScanDevices() found no devices, cannot test 'no links found' condition.")
		}
		t.Errorf("LinkTrain() with VID/DID 0xFFFF returned err: %v, want 'no downstream device matches the proto spec'", err)
	}
}

func TestLinkTrainRuns(t *testing.T) {
	oldGetLinks := getLinks
	oldTrainLoop := trainLoop
	oldOcpTestRunStart := ocpTestRunStart
	trainLoopCalled := false
	getLinks = func(devs pci.Dev, cfg *pb.LinkTrain) ([]*Linktest, error) {
		return []*Linktest{{
			Cfg: &pb.LinkTrain{Parallel: proto.Bool(true)},
		}}, nil
	}
	trainLoop = func(_ context.Context, lt *Linktest) {
		trainLoopCalled = true
		lt.Pass = true
	}
	ocpTestRunStart = func(cfg *pb.LinkTrain) { testRunEnd = &ocppb.TestRunEnd{} } // Mock to prevent panic
	defer func() {
		getLinks = oldGetLinks
		trainLoop = oldTrainLoop
		ocpTestRunStart = oldOcpTestRunStart
		testRunEnd = nil
	}()

	pass, err := LinkTrain(&pb.LinkTrain{LinkTarget: &pb.PcieLinkTarget{AllLinks: proto.Bool(true)}})
	if err != nil && err.Error() == "no pcie devices found" {
		t.Skipf("Skipping test: pci.ScanDevices() found no devices, cannot test full LinkTrain run.")
	}
	if err != nil {
		t.Errorf("LinkTrain() returned unexpected error: %v", err)
	}
	if !pass {
		t.Errorf("LinkTrain() returned pass=false, want true")
	}
	if !trainLoopCalled {
		t.Errorf("LinkTrain() did not call trainLoop")
	}
}

func TestGetSriovCapOffset(t *testing.T) {
	origReadLong := pciReadLong
	defer func() { pciReadLong = origReadLong }()

	testCases := []struct {
		name       string
		configMem  map[int32]uint32
		wantOffset int32
		wantErrSub string
	}{
		{
			name: "SR-IOV found at 0x100 (first ext cap)",
			configMem: map[int32]uint32{
				PcieExtCapStart: 0x00000010, // SR-IOV ID (0x0010), Next = 0
			},
			wantOffset: PcieExtCapStart,
		},
		{
			name: "SR-IOV found at 0x180 via chain traversal",
			configMem: map[int32]uint32{
				PcieExtCapStart: (0x180 << 20) | 0x0001, // AER ID (0x0001), Next = 0x180
				0x180:           0x00000010,             // SR-IOV ID (0x0010), Next = 0
			},
			wantOffset: 0x180,
		},
		{
			name: "SR-IOV not present, clean termination",
			configMem: map[int32]uint32{
				PcieExtCapStart: 0x00000001, // AER ID (0x0001), Next = 0
			},
			wantOffset: 0,
		},
		{
			name: "Capability chain loop detected",
			configMem: map[int32]uint32{
				PcieExtCapStart: (0x140 << 20) | 0x0001, // AER ID, Next = 0x140
				0x140:           (0x100 << 20) | 0x0002, // VC ID, Next = 0x100 (loop!)
			},
			wantErrSub: "Capability chain loops at 0x100",
		},
		{
			name: "Link down 0xFFFFFFFF on Cap Header",
			configMem: map[int32]uint32{
				PcieExtCapStart: 0xFFFFFFFF,
			},
			wantErrSub: "read 0xFFFFFFFF",
		},
		{
			name: "Unaligned pointer in chain",
			configMem: map[int32]uint32{
				PcieExtCapStart: (0x141 << 20) | 0x0001, // Next = 0x141 (unaligned)
			},
			wantErrSub: "unaligned pointer",
		},
		{
			name: "Offset out of range below 0x100",
			configMem: map[int32]uint32{
				PcieExtCapStart: (0x080 << 20) | 0x0001, // Next = 0x080 (< 0x100)
			},
			wantErrSub: "offset out of range",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			pciReadLong = func(dev pci.Dev, addr int32) uint32 {
				if val, ok := tc.configMem[addr]; ok {
					return val
				}
				return 0
			}

			gotOffset, err := getSriovCapOffset(pci.Dev{})
			if tc.wantErrSub != "" {
				if err == nil {
					t.Fatalf("getSriovCapOffset() expected error containing %q, got nil", tc.wantErrSub)
				}
				if !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Errorf("getSriovCapOffset() error = %v, want substring %q", err, tc.wantErrSub)
				}
			} else {
				if err != nil {
					t.Fatalf("getSriovCapOffset() unexpected error: %v", err)
				}
				if gotOffset != tc.wantOffset {
					t.Errorf("getSriovCapOffset() = 0x%x, want 0x%x", gotOffset, tc.wantOffset)
				}
			}
		})
	}
}

func TestGetPCIeExtCapOffset(t *testing.T) {
	origReadLong := pciReadLong
	defer func() { pciReadLong = origReadLong }()

	configMem := map[int32]uint32{
		PcieExtCapStart: (0x140 << 20) | 0x0001, // AER ID, Next = 0x140
		0x140:           (0x180 << 20) | 0x0010, // SR-IOV ID, Next = 0x180
		0x180:           (0x000 << 20) | 0x0019, // Secondary PCIe ID, Next = 0
	}
	pciReadLong = func(dev pci.Dev, addr int32) uint32 {
		if val, ok := configMem[addr]; ok {
			return val
		}
		return 0
	}

	testCases := []struct {
		name       string
		extCapID   uint16
		wantOffset int32
	}{
		{"Find AER at 0x100", 0x0001, 0x100},
		{"Find SR-IOV at 0x140", 0x0010, 0x140},
		{"Find Secondary PCIe at 0x180", 0x0019, 0x180},
		{"Not found DSN (0x0003)", 0x0003, 0},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := getPCIeExtCapOffset(pci.Dev{}, tc.extCapID)
			if err != nil {
				t.Fatalf("getPCIeExtCapOffset(0x%x) unexpected error: %v", tc.extCapID, err)
			}
			if got != tc.wantOffset {
				t.Errorf("getPCIeExtCapOffset(0x%x) = 0x%x, want 0x%x", tc.extCapID, got, tc.wantOffset)
			}
		})
	}
}

func TestExtendLinkTrainFields(t *testing.T) {
	origGetSriovCapOffset := getSriovCapOffset
	defer func() { getSriovCapOffset = origGetSriovCapOffset }()

	t.Run("SriovRecoveryEnabled_Found", func(t *testing.T) {
		getSriovCapOffset = func(dev pci.Dev) (int32, error) {
			return 0x200, nil
		}

		cfg := &pb.LinkTrain{
			RecoverSriovCapRegs: true,
		}
		if err := extendLinkTrainFields(pci.Dev{}, cfg, 0x40); err != nil {
			t.Fatalf("extendLinkTrainFields() unexpected error: %v", err)
		}

		if len(cfg.GetField()) != 16 {
			t.Fatalf("len(cfg.GetField()) = %d, want 16", len(cfg.GetField()))
		}

		for i := 0; i < 16; i++ {
			offset := uint32(i * 4)
			field := cfg.GetField()[i]
			wantName := fmt.Sprintf("SRIOVCapDword%02X", offset)
			if field.GetName() != wantName {
				t.Errorf("field[%d].Name = %q, want %q", i, field.GetName(), wantName)
			}
			if field.GetAddr() != 0x200+offset {
				t.Errorf("field[%d].Addr = 0x%x, want 0x%x", i, field.GetAddr(), 0x200+offset)
			}
			if field.GetState() != pb.LinkTrain_PciConfigField_S_RECOVER {
				t.Errorf("field[%d].State = %v, want S_RECOVER", i, field.GetState())
			}
			if field.GetSize() != pb.LinkTrain_PciConfigField_UINT32 {
				t.Errorf("field[%d].Size = %v, want UINT32", i, field.GetSize())
			}
			if field.GetMask() != 0xFFFFFFFF {
				t.Errorf("field[%d].Mask = 0x%x, want 0xFFFFFFFF", i, field.GetMask())
			}
		}
	})

	t.Run("SriovRecoveryEnabled_NotFound", func(t *testing.T) {
		getSriovCapOffset = func(dev pci.Dev) (int32, error) {
			return 0, nil
		}

		cfg := &pb.LinkTrain{
			RecoverSriovCapRegs: true,
		}
		if err := extendLinkTrainFields(pci.Dev{}, cfg, 0x40); err != nil {
			t.Fatalf("extendLinkTrainFields() unexpected error: %v", err)
		}

		if len(cfg.GetField()) != 0 {
			t.Errorf("len(cfg.GetField()) = %d, want 0 for clean no-op", len(cfg.GetField()))
		}
	})

	t.Run("SriovRecoveryDisabled", func(t *testing.T) {
		called := false
		getSriovCapOffset = func(dev pci.Dev) (int32, error) {
			called = true
			return 0x200, nil
		}

		cfg := &pb.LinkTrain{
			RecoverSriovCapRegs: false,
		}
		if err := extendLinkTrainFields(pci.Dev{}, cfg, 0x40); err != nil {
			t.Fatalf("extendLinkTrainFields() unexpected error: %v", err)
		}

		if called {
			t.Errorf("getSriovCapOffset() was called when recover_sriov_cap_regs is false")
		}
		if len(cfg.GetField()) != 0 {
			t.Errorf("len(cfg.GetField()) = %d, want 0", len(cfg.GetField()))
		}
	})

	t.Run("SriovRecoveryEnabled_ErrorPropagated", func(t *testing.T) {
		getSriovCapOffset = func(dev pci.Dev) (int32, error) {
			return 0, fmt.Errorf("simulated capability loop error")
		}

		cfg := &pb.LinkTrain{
			RecoverSriovCapRegs: true,
		}
		err := extendLinkTrainFields(pci.Dev{}, cfg, 0x40)
		if err == nil {
			t.Fatal("extendLinkTrainFields() expected error, got nil")
		}
		if !strings.Contains(err.Error(), "simulated capability loop error") {
			t.Errorf("extendLinkTrainFields() error = %v, want simulated error", err)
		}
		if !strings.Contains(err.Error(), "failed to get SR-IOV Extended Capability Structure's start offset") {
			t.Errorf("extendLinkTrainFields() error = %v, want context 'failed to get SR-IOV Extended Capability Structure's start offset'", err)
		}
	})

	t.Run("MultiFlagRecovery", func(t *testing.T) {
		getSriovCapOffset = func(dev pci.Dev) (int32, error) {
			return 0x180, nil
		}

		cfg := &pb.LinkTrain{
			RecoverPciConfigSpaceHeader: true,
			RecoverPcieCapCtrlRegs:      true,
			RecoverSriovCapRegs:         true,
		}
		if err := extendLinkTrainFields(pci.Dev{}, cfg, 0x40); err != nil {
			t.Fatalf("extendLinkTrainFields() unexpected error: %v", err)
		}

		// 16 DWORDs for base header (0x40 / 4) + 7 ctrl regs + 16 DWORDs for SR-IOV = 39 fields
		const wantTotal = 16 + 7 + 16
		if len(cfg.GetField()) != wantTotal {
			t.Fatalf("len(cfg.GetField()) = %d, want %d", len(cfg.GetField()), wantTotal)
		}

		// First 16 are base config
		for i := 0; i < 16; i++ {
			if !strings.HasPrefix(cfg.GetField()[i].GetName(), "BaseConfigDword") {
				t.Errorf("field[%d] = %s, want BaseConfigDword prefix", i, cfg.GetField()[i].GetName())
			}
		}
		// Next 7 are PCIe ctrl regs
		for i := 16; i < 23; i++ {
			if !strings.HasPrefix(cfg.GetField()[i].GetName(), "Pcie") {
				t.Errorf("field[%d] = %s, want Pcie prefix", i, cfg.GetField()[i].GetName())
			}
		}
		// Last 16 are SR-IOV
		for i := 23; i < 39; i++ {
			if !strings.HasPrefix(cfg.GetField()[i].GetName(), "SRIOVCapDword") {
				t.Errorf("field[%d] = %s, want SRIOVCapDword prefix", i, cfg.GetField()[i].GetName())
			}
		}
	})
}

func TestMatchID(t *testing.T) {
	testCases := []struct {
		name string
		want *uint32
		got  uint16
		ok   bool
	}{
		{name: "unset is a wildcard", want: nil, got: 0x1ae0, ok: true},
		{name: "match", want: proto.Uint32(0x1ae0), got: 0x1ae0, ok: true},
		{name: "mismatch", want: proto.Uint32(0x8086), got: 0x1ae0, ok: false},
		{name: "set to zero matches only zero", want: proto.Uint32(0), got: 0x1ae0, ok: false},
		{name: "out of 16-bit range never matches", want: proto.Uint32(0x11ae0), got: 0x1ae0, ok: false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchID(tc.want, tc.got); got != tc.ok {
				t.Errorf("matchID(%v, %#x) = %v, want %v", tc.want, tc.got, got, tc.ok)
			}
		})
	}
}

func TestMatchIDs(t *testing.T) {
	testCases := []struct {
		name string
		want []uint32
		got  uint16
		ok   bool
	}{
		{name: "nil slice is a wildcard", want: nil, got: 0x1ae0, ok: true},
		{name: "empty slice is a wildcard", want: []uint32{}, got: 0x1ae0, ok: true},
		{name: "single match", want: []uint32{0x1ae0}, got: 0x1ae0, ok: true},
		{name: "any entry matches", want: []uint32{0x8086, 0x1ae0}, got: 0x1ae0, ok: true},
		{name: "mismatch", want: []uint32{0x8086, 0x1000}, got: 0x1ae0, ok: false},
		{name: "out of 16-bit range never matches", want: []uint32{0x11ae0}, got: 0x1ae0, ok: false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchIDs(tc.want, tc.got); got != tc.ok {
				t.Errorf("matchIDs(%v, %#x) = %v, want %v", tc.want, tc.got, got, tc.ok)
			}
		})
	}
}

func TestMatchLinkTarget(t *testing.T) {
	// An example link: an endpoint USP 1ae0:0075 behind a CPU root port DSP
	// 8086:352a at 0000:15:01.0.
	usp := pci.PCIDevInfo{VendorID: 0x1ae0, DeviceID: 0x0075}
	dsp := pci.PCIDevInfo{VendorID: 0x8086, DeviceID: 0x352a, Bus: 0x15, Dev: 1}
	testCases := []struct {
		name   string
		target *pb.PcieLinkTarget
		want   bool
	}{
		{
			name:   "no link target matches any link",
			target: nil,
			want:   true,
		},
		{
			name:   "empty link target matches any link",
			target: &pb.PcieLinkTarget{},
			want:   true,
		},
		{
			name: "usp only matches",
			target: &pb.PcieLinkTarget{
				UspVendorId:  proto.Uint32(0x1ae0),
				UspDeviceIds: []uint32{0x0075},
			},
			want: true,
		},
		{
			name: "dsp only matches",
			target: &pb.PcieLinkTarget{
				DspVendorId:  proto.Uint32(0x8086),
				DspDeviceIds: []uint32{0x352a},
			},
			want: true,
		},
		{
			name: "usp_device_ids and dsp_device_ids match",
			target: &pb.PcieLinkTarget{
				UspVendorId:  proto.Uint32(0x1ae0),
				UspDeviceIds: []uint32{0x0074, 0x0075},
				DspVendorId:  proto.Uint32(0x8086),
				DspDeviceIds: []uint32{0x352a, 0x352c, 0x352d},
			},
			want: true,
		},
		{
			name: "usp_device_ids mismatches",
			target: &pb.PcieLinkTarget{
				UspVendorId:  proto.Uint32(0x1ae0),
				UspDeviceIds: []uint32{0x0074, 0x0076},
				DspVendorId:  proto.Uint32(0x8086),
				DspDeviceIds: []uint32{0x352a, 0x352c},
			},
			want: false,
		},
		{
			name: "dsp_device_ids mismatches",
			target: &pb.PcieLinkTarget{
				UspVendorId:  proto.Uint32(0x1ae0),
				UspDeviceIds: []uint32{0x0075},
				DspVendorId:  proto.Uint32(0x8086),
				DspDeviceIds: []uint32{0x352c, 0x352d},
			},
			want: false,
		},
		{
			name: "vendor only wildcard matches both ends",
			target: &pb.PcieLinkTarget{
				UspVendorId: proto.Uint32(0x1ae0),
				DspVendorId: proto.Uint32(0x8086),
			},
			want: true,
		},
		{
			name: "usp mismatches",
			target: &pb.PcieLinkTarget{
				UspVendorId:  proto.Uint32(0x1ae0),
				UspDeviceIds: []uint32{0x0076},
				DspVendorId:  proto.Uint32(0x8086),
				DspDeviceIds: []uint32{0x352a},
			},
			want: false,
		},
		{
			name: "dsp mismatches",
			target: &pb.PcieLinkTarget{
				UspVendorId:  proto.Uint32(0x1ae0),
				UspDeviceIds: []uint32{0x0075},
				DspVendorId:  proto.Uint32(0x1ae0),
				DspDeviceIds: []uint32{0x0075},
			},
			want: false,
		},
		{
			name: "both ends mismatch",
			target: &pb.PcieLinkTarget{
				UspVendorId: proto.Uint32(0x1000),
				DspVendorId: proto.Uint32(0x1000),
			},
			want: false,
		},
		{
			name: "field set to zero is not a wildcard",
			target: &pb.PcieLinkTarget{
				UspVendorId: proto.Uint32(0x1ae0),
				DspVendorId: proto.Uint32(0),
			},
			want: false,
		},
		{
			name: "dsp bdf and ids match",
			target: &pb.PcieLinkTarget{
				UspVendorId: proto.Uint32(0x1ae0),
				DspVendorId: proto.Uint32(0x8086),
				DspBdfs:     []string{"0000:37:01.0", "0000:15:01.0"},
			},
			want: true,
		},
		{
			name: "dsp ids match but dsp bdf mismatches",
			target: &pb.PcieLinkTarget{
				DspVendorId:  proto.Uint32(0x8086),
				DspDeviceIds: []uint32{0x352a},
				DspBdfs:      []string{"0000:37:01.0"},
			},
			want: false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchLinkTarget(usp, dsp, tc.target); got != tc.want {
				t.Errorf("matchLinkTarget(%v, %v, %v) = %v, want %v", usp, dsp, tc.target, got, tc.want)
			}
		})
	}
}

func TestMatchBDF(t *testing.T) {
	dev := pci.PCIDevInfo{Domain: 0, Bus: 0xb8, Dev: 0, Func: 0}
	testCases := []struct {
		name string
		bdfs []string
		want bool
	}{
		{name: "empty list is a wildcard", bdfs: nil, want: true},
		{name: "exact match", bdfs: []string{"0000:b8:00.0"}, want: true},
		{name: "upper case hex matches", bdfs: []string{"0000:B8:00.0"}, want: true},
		{name: "any entry matches", bdfs: []string{"0000:16:00.0", "0000:b8:00.0"}, want: true},
		{name: "different bus", bdfs: []string{"0000:98:00.0"}, want: false},
		{name: "different domain", bdfs: []string{"0001:b8:00.0"}, want: false},
		{name: "different function", bdfs: []string{"0000:b8:00.1"}, want: false},
		{name: "malformed entry never matches", bdfs: []string{"b8:00.0"}, want: false},
		{name: "malformed entry is skipped", bdfs: []string{"b8:00.0", "0000:b8:00.0"}, want: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchBDF(tc.bdfs, dev); got != tc.want {
				t.Errorf("matchBDF(%q, %v) = %v, want %v", tc.bdfs, dev, got, tc.want)
			}
		})
	}
}

func TestValidateLinkTarget(t *testing.T) {
	testCases := []struct {
		name    string
		target  *pb.PcieLinkTarget
		wantErr bool
	}{
		{name: "nil target", target: nil, wantErr: true},
		{name: "empty target", target: &pb.PcieLinkTarget{}, wantErr: true},
		{name: "all_links false", target: &pb.PcieLinkTarget{AllLinks: proto.Bool(false)}, wantErr: true},
		{name: "all_links true", target: &pb.PcieLinkTarget{AllLinks: proto.Bool(true)}},
		{name: "usp_vendor_id only", target: &pb.PcieLinkTarget{UspVendorId: proto.Uint32(0x1ae0)}},
		{name: "usp_device_ids only", target: &pb.PcieLinkTarget{UspDeviceIds: []uint32{0x0074, 0x0075}}},
		{name: "usp_bdfs only", target: &pb.PcieLinkTarget{UspBdfs: []string{"0000:16:00.0"}}},
		{name: "dsp_vendor_id only", target: &pb.PcieLinkTarget{DspVendorId: proto.Uint32(0x8086)}},
		{name: "dsp_device_ids only", target: &pb.PcieLinkTarget{DspDeviceIds: []uint32{0x352a, 0x352c}}},
		{name: "dsp_bdfs only", target: &pb.PcieLinkTarget{DspBdfs: []string{"0000:15:01.0"}}},
		{name: "usp_vendor_id zero is a filter", target: &pb.PcieLinkTarget{UspVendorId: proto.Uint32(0)}},
		{
			name:    "zero in usp_device_ids rejected",
			target:  &pb.PcieLinkTarget{UspDeviceIds: []uint32{0x0075, 0}},
			wantErr: true,
		},
		{
			name:    "zero in dsp_device_ids rejected",
			target:  &pb.PcieLinkTarget{DspDeviceIds: []uint32{0, 0x352a}},
			wantErr: true,
		},
		{
			name: "valid bdfs",
			target: &pb.PcieLinkTarget{
				UspBdfs: []string{"0000:16:00.0", "10000:e1:00.0"},
				DspBdfs: []string{"0000:15:01.0"},
			},
		},
		{
			name:    "usp bdf without domain",
			target:  &pb.PcieLinkTarget{UspBdfs: []string{"0000:16:00.0", "16:00.0"}},
			wantErr: true,
		},
		{
			name:    "dsp bdf without function",
			target:  &pb.PcieLinkTarget{DspBdfs: []string{"0000:15:01"}},
			wantErr: true,
		},
		{
			name:    "bus number only",
			target:  &pb.PcieLinkTarget{UspBdfs: []string{"16"}},
			wantErr: true,
		},
		{
			name:    "all_links true with malformed bdf",
			target:  &pb.PcieLinkTarget{AllLinks: proto.Bool(true), DspBdfs: []string{"15:01.0"}},
			wantErr: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateLinkTarget(tc.target)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Errorf("validateLinkTarget(%v) = %v, want error: %v", tc.target, err, tc.wantErr)
			}
		})
	}
}

func TestLinkTrainRejectsMalformedBDF(t *testing.T) {
	oldPciScanDevices := pciScanDevices
	defer func() { pciScanDevices = oldPciScanDevices }()
	pciScanDevices = func() pci.Dev {
		t.Error("LinkTrain() scanned the PCI devices despite a malformed BDF")
		return pci.Dev{}
	}
	cfg := &pb.LinkTrain{
		LinkTarget: &pb.PcieLinkTarget{DspBdfs: []string{"15:01.0"}},
	}
	_, err := LinkTrain(cfg)
	if err == nil || !strings.Contains(err.Error(), "malformed BDF") {
		t.Errorf("LinkTrain(%v) = %v, want a malformed BDF error", cfg, err)
	}
}

func TestLinkTrainRejectsEmptyLinkTarget(t *testing.T) {
	oldPciScanDevices := pciScanDevices
	defer func() { pciScanDevices = oldPciScanDevices }()
	pciScanDevices = func() pci.Dev {
		t.Error("LinkTrain() scanned the PCI devices despite an empty link_target")
		return pci.Dev{}
	}
	for name, cfg := range map[string]*pb.LinkTrain{
		"no link_target":    {},
		"empty link_target": {LinkTarget: &pb.PcieLinkTarget{}},
		"all_links false":   {LinkTarget: &pb.PcieLinkTarget{AllLinks: proto.Bool(false)}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := LinkTrain(cfg)
			if err == nil || !strings.Contains(err.Error(), "all_links") {
				t.Errorf("LinkTrain(%v) = %v, want an error about the missing filter and all_links", cfg, err)
			}
		})
	}
}

func TestOverrideUSPBDFs(t *testing.T) {
	spec := func() *pb.LinkTrain {
		return &pb.LinkTrain{
			LinkTarget: &pb.PcieLinkTarget{UspBdfs: []string{"0000:16:00.0"}},
		}
	}
	overridden := func(bdfs ...string) *pb.LinkTrain {
		return &pb.LinkTrain{LinkTarget: &pb.PcieLinkTarget{UspBdfs: bdfs}}
	}
	testCases := []struct {
		name    string
		cfg     *pb.LinkTrain
		bdfs    []string
		want    *pb.LinkTrain
		wantErr string // A substring of the error; empty means no error.
	}{
		{
			name: "creates the link target",
			cfg:  &pb.LinkTrain{Iterations: 10},
			bdfs: []string{"0000:38:00.0"},
			want: &pb.LinkTrain{
				Iterations: 10,
				LinkTarget: &pb.PcieLinkTarget{UspBdfs: []string{"0000:38:00.0"}},
			},
		},
		{
			name: "replaces only the usp bdfs of the link target",
			cfg: &pb.LinkTrain{
				LinkTarget: &pb.PcieLinkTarget{
					UspVendorId: proto.Uint32(0x1ae0),
					UspBdfs:     []string{"0000:16:00.0"},
					DspBdfs:     []string{"0000:37:01.0"},
				},
			},
			bdfs: []string{"0000:38:00.0"},
			want: &pb.LinkTrain{
				LinkTarget: &pb.PcieLinkTarget{
					UspVendorId: proto.Uint32(0x1ae0),
					UspBdfs:     []string{"0000:38:00.0"},
					DspBdfs:     []string{"0000:37:01.0"},
				},
			},
		},
		{
			name: "multiple bdfs",
			cfg:  spec(),
			bdfs: strings.Split("0000:38:00.0,10000:e1:00.0", ","),
			want: overridden("0000:38:00.0", "10000:e1:00.0"),
		},
		{
			name: "trailing comma",
			cfg:  spec(),
			bdfs: strings.Split("0000:38:00.0,", ","),
			want: overridden("0000:38:00.0"),
		},
		{
			name: "leading comma",
			cfg:  spec(),
			bdfs: strings.Split(",0000:38:00.0", ","),
			want: overridden("0000:38:00.0"),
		},
		{
			name: "whitespace around entries",
			cfg:  spec(),
			bdfs: strings.Split("0000:38:00.0, 0000:b8:00.0 ,\t", ","),
			want: overridden("0000:38:00.0", "0000:b8:00.0"),
		},
		{
			name: "uppercase hex",
			cfg:  spec(),
			bdfs: []string{"0000:B8:00.0"},
			want: overridden("0000:B8:00.0"),
		},
		{
			name:    "empty input",
			cfg:     spec(),
			bdfs:    strings.Split("", ","),
			want:    spec(),
			wantErr: "no valid USP BDF given",
		},
		{
			name:    "all blank entries",
			cfg:     spec(),
			bdfs:    strings.Split(" , ,", ","),
			want:    spec(),
			wantErr: "no valid USP BDF given",
		},
		{
			name:    "nil bdfs",
			cfg:     spec(),
			want:    spec(),
			wantErr: "no valid USP BDF given",
		},
		{
			name:    "malformed entry",
			cfg:     spec(),
			bdfs:    []string{"0000:38:00.0", "zz"},
			want:    spec(),
			wantErr: "malformed USP BDF",
		},
		{
			name:    "bus number only",
			cfg:     spec(),
			bdfs:    []string{"38"},
			want:    spec(),
			wantErr: "malformed USP BDF",
		},
		{
			name:    "bus out of range",
			cfg:     spec(),
			bdfs:    []string{"0000:100:00.0"},
			want:    spec(),
			wantErr: "malformed USP BDF",
		},
		{
			name:    "nil cfg",
			bdfs:    []string{"0000:38:00.0"},
			wantErr: "nil LinkTrain config",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := OverrideUSPBDFs(tc.cfg, tc.bdfs)
			if tc.wantErr == "" {
				if err != nil {
					t.Errorf("OverrideUSPBDFs(%q) = %v, want nil", tc.bdfs, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("OverrideUSPBDFs(%q) = %v, want an error containing %q", tc.bdfs, err, tc.wantErr)
			}
			if diff := cmp.Diff(tc.want, tc.cfg, protocmp.Transform()); diff != "" {
				t.Errorf("OverrideUSPBDFs(%q) returned diff (-want +got):\n%s", tc.bdfs, diff)
			}
		})
	}
}

func TestOverrideUSPBDFsCopiesInput(t *testing.T) {
	cfg := &pb.LinkTrain{}
	bdfs := []string{"0000:38:00.0"}
	if err := OverrideUSPBDFs(cfg, bdfs); err != nil {
		t.Fatalf("OverrideUSPBDFs(%q) = %v, want nil", bdfs, err)
	}
	bdfs[0] = "0000:b8:00.0"
	if got := cfg.GetLinkTarget().GetUspBdfs(); !slices.Equal(got, []string{"0000:38:00.0"}) {
		t.Errorf("UspBdfs = %q after changing the input, want [\"0000:38:00.0\"]", got)
	}
}

func TestMatchTestTargetSkipsUnlistedUSP(t *testing.T) {
	pci.Init()
	defer pci.Cleanup()
	devs := pci.ScanDevices()
	if !devs.Valid() {
		t.Skip("Skipping test: pci.ScanDevices() found no devices.")
	}
	// No real device has this BDF or these IDs, so every device must be skipped
	// before its DSP is looked up.
	for _, target := range []*pb.PcieLinkTarget{
		{UspBdfs: []string{"ffff:ff:1f.7"}},
		{UspVendorId: proto.Uint32(0xffff)},
		{UspDeviceIds: []uint32{0xffff}},
	} {
		cfg := &pb.LinkTrain{LinkTarget: target}
		for dev := devs; dev.Valid(); dev = dev.GetNext() {
			tt, err := matchTestTarget(dev, cfg)
			if tt != nil || err != nil {
				t.Errorf("matchTestTarget(%s, %v) = (%v, %v), want (nil, nil)", dev.BDFString(), cfg, tt, err)
			}
		}
	}
}

func TestGetLinksSkipsUnmatchedDevices(t *testing.T) {
	oldMatchTestTarget := matchTestTarget
	defer func() { matchTestTarget = oldMatchTestTarget }()
	called := 0
	// A skipped device must not stop the scan, so every device is expected to
	// be offered to matchTestTarget.
	matchTestTarget = func(dev pci.Dev, cfg *pb.LinkTrain) (*testTarget, error) {
		called++
		return nil, nil
	}
	pci.Init()
	defer pci.Cleanup()
	devs := pci.ScanDevices()
	if !devs.Valid() {
		t.Skip("Skipping test: pci.ScanDevices() found no devices.")
	}
	wantCalled := 0
	for dev := devs; dev.Valid(); dev = dev.GetNext() {
		wantCalled++
	}
	linktests, err := getLinks(devs, &pb.LinkTrain{})
	if err != nil {
		t.Errorf("getLinks() returned unexpected error: %v", err)
	}
	if len(linktests) != 0 {
		t.Errorf("getLinks() returned %d link tests, want 0", len(linktests))
	}
	if called != wantCalled {
		t.Errorf("getLinks() called matchTestTarget %d times, want %d (one per device)", called, wantCalled)
	}
}

func TestGetLinksWrapsMatchTestTargetError(t *testing.T) {
	oldMatchTestTarget := matchTestTarget
	defer func() { matchTestTarget = oldMatchTestTarget }()
	wantErr := &TrainError{Code: ErrLinkDown, Message: "injected"}
	matchTestTarget = func(dev pci.Dev, cfg *pb.LinkTrain) (*testTarget, error) {
		return nil, wantErr
	}
	pci.Init()
	defer pci.Cleanup()
	devs := pci.ScanDevices()
	if !devs.Valid() {
		t.Skip("Skipping test: pci.ScanDevices() found no devices.")
	}
	bdf := devs.BDFString()

	_, err := getLinks(devs, &pb.LinkTrain{})
	if err == nil {
		t.Fatalf("getLinks() returned nil error, want the injected error")
	}
	// The error must name the device it happened on.
	if !strings.Contains(err.Error(), bdf) {
		t.Errorf("getLinks() error = %q, want it to contain the BDF %q", err.Error(), bdf)
	}
	// Wrapping must not hide the underlying TrainError.
	var te *TrainError
	if !errors.As(err, &te) {
		t.Fatalf("errors.As(%v, *TrainError) = false, want true", err)
	}
	if te.Code != ErrLinkDown {
		t.Errorf("unwrapped error code = %v, want %v", te.Code, ErrLinkDown)
	}
	if !errors.Is(err, error(wantErr)) {
		t.Errorf("errors.Is(%v, wantErr) = false, want true", err)
	}
}

func TestBDFStr(t *testing.T) {
	testCases := []struct {
		name string
		info pci.PCIDevInfo
		want string
	}{
		{
			name: "root port",
			info: pci.PCIDevInfo{Domain: 0, Bus: 0x15, Dev: 0x01, Func: 0},
			want: "0000:15:01.0",
		},
		{
			name: "endpoint",
			info: pci.PCIDevInfo{Domain: 0, Bus: 0xb8, Dev: 0, Func: 0},
			want: "0000:b8:00.0",
		},
		{
			name: "non-zero domain and function",
			info: pci.PCIDevInfo{Domain: 0x1a, Bus: 0xff, Dev: 0x1f, Func: 7},
			want: "001a:ff:1f.7",
		},
		{
			name: "domain wider than 16 bits, e.g. Intel VMD",
			info: pci.PCIDevInfo{Domain: 0x10000, Bus: 0xe1, Dev: 0, Func: 0},
			want: "10000:e1:00.0",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.info.BDFStr(); got != tc.want {
				t.Errorf("BDFStr() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGetPCIeCapOffset(t *testing.T) {
	origReadByte := pciReadByte
	origReadWord := pciReadWord
	defer func() {
		pciReadByte = origReadByte
		pciReadWord = origReadWord
	}()

	testCases := []struct {
		name string
		// capPtr is the first capability pointer, read from pci.RegCapPtr.
		capPtr uint8
		// configMem maps a capability offset to its 16-bit header.
		configMem  map[int32]uint16
		wantOffset int32
		// wantCode is ErrNone when no error is expected.
		wantCode TrainErrorCode
	}{
		{
			name:       "PCIe capability found",
			capPtr:     0x40,
			configMem:  map[int32]uint16{0x40: pci.CapIDExp},
			wantOffset: 0x40,
		},
		{
			name:      "link down reads 0xffff",
			capPtr:    0x40,
			configMem: map[int32]uint16{0x40: 0xFFFF},
			wantCode:  ErrLinkDown,
		},
		{
			name:     "unaligned capability pointer",
			capPtr:   0x41,
			wantCode: ErrCapChainUnaligned,
		},
		{
			name:      "capability chain loops",
			capPtr:    0x40,
			configMem: map[int32]uint16{0x40: 0x4005}, // cap ID 0x05, next pointer 0x40.
			wantCode:  ErrCapChainLoop,
		},
		{
			name:      "PCIe capability not found",
			capPtr:    0x40,
			configMem: map[int32]uint16{0x40: 0x0005}, // cap ID 0x05, end of the chain.
			wantCode:  ErrPCIeCapNotFound,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			pciReadByte = func(dev pci.Dev, addr int32) uint8 {
				if addr == pci.RegCapPtr {
					return tc.capPtr
				}
				return 0
			}
			pciReadWord = func(dev pci.Dev, addr int32) uint16 { return tc.configMem[addr] }

			offset, err := getPCIeCapOffset(pci.Dev{})
			if tc.wantCode == ErrNone {
				if err != nil {
					t.Fatalf("getPCIeCapOffset() returned unexpected error: %v", err)
				}
				if offset != tc.wantOffset {
					t.Errorf("getPCIeCapOffset() = 0x%x, want 0x%x", offset, tc.wantOffset)
				}
				return
			}
			if err == nil {
				t.Fatalf("getPCIeCapOffset() = (0x%x, nil), want error code %v", offset, tc.wantCode)
			}
			if err.Code != tc.wantCode {
				t.Errorf("getPCIeCapOffset() returned error %v (code %v), want code %v", err, err.Code, tc.wantCode)
			}
			if !strings.Contains(err.Error(), tc.wantCode.String()) {
				t.Errorf("err.Error() = %q, want substring %q", err.Error(), tc.wantCode.String())
			}
		})
	}
	if got := ErrNone.String(); got != "no error" {
		t.Errorf("ErrNone.String() = %q, want %q", got, "no error")
	}
}

func TestGetPCIeCapOffsetLinkDownIsTrainError(t *testing.T) {
	origReadByte := pciReadByte
	origReadWord := pciReadWord
	defer func() {
		pciReadByte = origReadByte
		pciReadWord = origReadWord
	}()
	pciReadByte = func(dev pci.Dev, addr int32) uint8 { return 0x40 }
	pciReadWord = func(dev pci.Dev, addr int32) uint16 { return 0xFFFF }

	// The caller propagates the result as a plain error, so it must still be
	// recoverable with errors.As.
	var err error = mustCapOffsetError(t)
	var te *TrainError
	if !errors.As(err, &te) {
		t.Fatalf("errors.As(%v, *TrainError) = false, want true", err)
	}
	if te.Code != ErrLinkDown {
		t.Errorf("error code = %v, want %v", te.Code, ErrLinkDown)
	}
	if needFieldCheck(err) {
		t.Errorf("needFieldCheck(%v) = true, want false", err)
	}
}

// mustCapOffsetError returns the error from getPCIeCapOffset, failing the test
// if there is none.
func mustCapOffsetError(t *testing.T) *TrainError {
	t.Helper()
	offset, err := getPCIeCapOffset(pci.Dev{})
	if err == nil {
		t.Fatalf("getPCIeCapOffset() = (0x%x, nil), want an error", offset)
	}
	return err
}

func TestMatchTestTarget(t *testing.T) {
	pci.Init()
	defer pci.Cleanup()
	devs := pci.ScanDevices()
	if !devs.Valid() {
		t.Skip("Skipping test: pci.ScanDevices() found no devices.")
	}
	var pf0Dev pci.Dev
	for dev := devs; dev.Valid(); dev = dev.GetNext() {
		if d := dev.GetDevInfo(); d.Dev == 0 && d.Func == 0 {
			pf0Dev = dev
			break
		}
	}
	if !pf0Dev.Valid() {
		t.Skip("Skipping test: no device with dev=0, func=0 found.")
	}
	d := pf0Dev.GetDevInfo()

	origGetCap := getPCIeCapOffset
	origReadWord := pciReadWord
	origReadByte := pciReadByte
	origFindDSP := findDSP
	t.Cleanup(func() {
		getPCIeCapOffset = origGetCap
		pciReadWord = origReadWord
		pciReadByte = origReadByte
		findDSP = origFindDSP
	})

	t.Run("non-zero device or function is skipped", func(t *testing.T) {
		for dev := devs; dev.Valid(); dev = dev.GetNext() {
			if d := dev.GetDevInfo(); d.Dev != 0 || d.Func != 0 {
				if got, err := matchTestTarget(dev, &pb.LinkTrain{}); got != nil || err != nil {
					t.Errorf("matchTestTarget(%s) = (%v, %v), want (nil, nil)", dev.BDFString(), got, err)
				}
				return
			}
		}
	})

	t.Run("USP PCIe capability error skips device", func(t *testing.T) {
		getPCIeCapOffset = func(pci.Dev) (int32, *TrainError) {
			return 0, &TrainError{Code: ErrPCIeCapNotFound, Message: "no cap"}
		}
		if got, err := matchTestTarget(pf0Dev, &pb.LinkTrain{}); got != nil || err != nil {
			t.Errorf("matchTestTarget() = (%v, %v), want (nil, nil)", got, err)
		}
	})

	t.Run("root port type is skipped", func(t *testing.T) {
		getPCIeCapOffset = func(pci.Dev) (int32, *TrainError) { return 0x40, nil }
		pciReadWord = func(pci.Dev, int32) uint16 { return 0x4 << 4 } // Root Port (PCIe Device/Port Type 0x4)
		if got, err := matchTestTarget(pf0Dev, &pb.LinkTrain{}); got != nil || err != nil {
			t.Errorf("matchTestTarget() = (%v, %v), want (nil, nil)", got, err)
		}
	})

	t.Run("internal switch bridge 0x06:0x80 is skipped", func(t *testing.T) {
		getPCIeCapOffset = func(pci.Dev) (int32, *TrainError) { return 0x40, nil }
		pciReadWord = func(pci.Dev, int32) uint16 { return pci.ExpTypeUpstream << 4 }
		pciReadByte = func(_ pci.Dev, addr int32) uint8 {
			if addr == 0x0B {
				return 0x06
			}
			return 0x80
		}
		if got, err := matchTestTarget(pf0Dev, &pb.LinkTrain{}); got != nil || err != nil {
			t.Errorf("matchTestTarget() = (%v, %v), want (nil, nil)", got, err)
		}
	})

	t.Run("FindDSP error is propagated", func(t *testing.T) {
		getPCIeCapOffset = func(pci.Dev) (int32, *TrainError) { return 0x40, nil }
		pciReadWord = func(pci.Dev, int32) uint16 { return pci.ExpTypeEndpoint << 4 }
		pciReadByte = func(pci.Dev, int32) uint8 { return 0 }
		findDSP = func(pci.Dev) (pci.Dev, error) { return pci.Dev{}, errors.New("no dsp") }
		if got, err := matchTestTarget(pf0Dev, &pb.LinkTrain{}); err == nil || got != nil {
			t.Errorf("matchTestTarget() = (%v, %v), want (nil, error)", got, err)
		}
	})

	t.Run("link_target mismatch skips link", func(t *testing.T) {
		getPCIeCapOffset = func(pci.Dev) (int32, *TrainError) { return 0x40, nil }
		pciReadWord = func(pci.Dev, int32) uint16 { return pci.ExpTypeEndpoint << 4 }
		pciReadByte = func(pci.Dev, int32) uint8 { return 0 }
		findDSP = func(pci.Dev) (pci.Dev, error) { return pf0Dev, nil }
		cfg := &pb.LinkTrain{
			LinkTarget: &pb.PcieLinkTarget{
				DspVendorId: proto.Uint32(uint32(d.VendorID) ^ 1),
			},
		}
		if got, err := matchTestTarget(pf0Dev, cfg); got != nil || err != nil {
			t.Errorf("matchTestTarget() = (%v, %v), want (nil, nil)", got, err)
		}
	})

	t.Run("DSP PCIe capability error skips link", func(t *testing.T) {
		calls := 0
		getPCIeCapOffset = func(pci.Dev) (int32, *TrainError) {
			calls++
			if calls == 1 {
				return 0x40, nil
			}
			return 0, &TrainError{Code: ErrLinkDown, Message: "dsp down"}
		}
		pciReadWord = func(pci.Dev, int32) uint16 { return pci.ExpTypeEndpoint << 4 }
		pciReadByte = func(pci.Dev, int32) uint8 { return 0 }
		findDSP = func(pci.Dev) (pci.Dev, error) { return pf0Dev, nil }
		if got, err := matchTestTarget(pf0Dev, &pb.LinkTrain{}); got != nil || err != nil {
			t.Errorf("matchTestTarget() = (%v, %v), want (nil, nil)", got, err)
		}
	})

	t.Run("matching link returns testTarget", func(t *testing.T) {
		calls := 0
		getPCIeCapOffset = func(pci.Dev) (int32, *TrainError) {
			calls++
			if calls == 1 {
				return 0x40, nil
			}
			return 0x80, nil
		}
		pciReadWord = func(pci.Dev, int32) uint16 { return pci.ExpTypeEndpoint << 4 }
		pciReadByte = func(pci.Dev, int32) uint8 { return 0 }
		findDSP = func(pci.Dev) (pci.Dev, error) { return pf0Dev, nil }
		cfg := &pb.LinkTrain{
			LinkTarget: &pb.PcieLinkTarget{
				UspVendorId: proto.Uint32(uint32(d.VendorID)),
				DspVendorId: proto.Uint32(uint32(d.VendorID)),
			},
		}
		got, err := matchTestTarget(pf0Dev, cfg)
		if err != nil || got == nil {
			t.Fatalf("matchTestTarget() = (%v, %v), want non-nil target", got, err)
		}
		if got.uspCapOffset != 0x40 || got.dspCapOffset != 0x80 {
			t.Errorf("matchTestTarget() offsets = (%#x, %#x), want (0x40, 0x80)", got.uspCapOffset, got.dspCapOffset)
		}
	})
}

func TestGetLinksBuildsLinktest(t *testing.T) {
	pci.Init()
	defer pci.Cleanup()
	devs := pci.ScanDevices()
	if !devs.Valid() {
		t.Skip("Skipping test: pci.ScanDevices() found no devices.")
	}

	origMatch := matchTestTarget
	origSriov := getSriovCapOffset
	t.Cleanup(func() {
		matchTestTarget = origMatch
		getSriovCapOffset = origSriov
	})

	matched := false
	matchTestTarget = func(dev pci.Dev, _ *pb.LinkTrain) (*testTarget, error) {
		if matched {
			return nil, nil
		}
		matched = true
		return &testTarget{usp: dev, dsp: dev, uspCapOffset: 0x40, dspCapOffset: 0x80}, nil
	}

	t.Run("populates Linktest and defaults", func(t *testing.T) {
		matched = false
		lts, err := getLinks(devs, &pb.LinkTrain{})
		if err != nil {
			t.Fatalf("getLinks() unexpected error: %v", err)
		}
		if len(lts) != 1 {
			t.Fatalf("len(getLinks()) = %d, want 1", len(lts))
		}
		lt := lts[0]
		if lt.uspPCIeCapOffset != 0x40 || lt.dspPCIeCapOffset != 0x80 {
			t.Errorf("cap offsets = (%#x, %#x), want (0x40, 0x80)", lt.uspPCIeCapOffset, lt.dspPCIeCapOffset)
		}
		if lt.Cfg.GetUspBdf() != devs.BDFString() || lt.Cfg.GetDspBdf() != devs.BDFString() {
			t.Errorf("BDFs = (%q, %q), want %q", lt.Cfg.GetUspBdf(), lt.Cfg.GetDspBdf(), devs.BDFString())
		}
		if lt.linkStatusPollInterval != defaultLinkStatusPollInterval ||
			lt.linkUpTimeout != defaultLinkUpTimeout ||
			lt.linkUpStableDelay != defaultLinkUpStableDelay ||
			lt.linkDownTimeout != defaultLinkDownTimeout {
			t.Errorf("polling durations = (%v, %v, %v, %v), want (%v, %v, %v, %v)",
				lt.linkStatusPollInterval, lt.linkUpTimeout, lt.linkUpStableDelay, lt.linkDownTimeout,
				defaultLinkStatusPollInterval, defaultLinkUpTimeout, defaultLinkUpStableDelay, defaultLinkDownTimeout)
		}
	})

	t.Run("propagates extendLinkTrainFields error", func(t *testing.T) {
		matched = false
		getSriovCapOffset = func(pci.Dev) (int32, error) {
			return 0, errors.New("sriov broken")
		}
		_, err := getLinks(devs, &pb.LinkTrain{RecoverSriovCapRegs: true})
		if err == nil || !strings.Contains(err.Error(), "sriov broken") {
			t.Errorf("getLinks() error = %v, want sriov broken error", err)
		}
	})
}

func TestRetrainHandshake(t *testing.T) {
	const (
		dspCap    = int32(0x80)
		uspCap    = int32(0x40)
		secExtCap = int32(0x180)

		lnkStaSpeedGen5 = uint16(0x0005)
		lnkStaSpeedGen4 = uint16(0x0004)
		lnkStaAutBW     = uint16(0x8000)
	)

	saveHooks := func(t *testing.T) {
		t.Helper()
		origReadWord := pciReadWord
		origReadLong := pciReadLong
		origWriteWord := pciWriteWord
		origFindCap := pciFindCapability
		t.Cleanup(func() {
			pciReadWord = origReadWord
			pciReadLong = origReadLong
			pciWriteWord = origWriteWord
			pciFindCapability = origFindCap
		})
	}

	newLinktest := func() *Linktest {
		return &Linktest{
			uspPCIeCapOffset:         uspCap,
			dspPCIeCapOffset:         dspCap,
			initialSpeed:             lnkStaSpeedGen5,
			reenableWaitAfterDisable: 1 * time.Millisecond,
			linkStatusPollInterval:   1 * time.Millisecond,
			linkUpTimeout:            100 * time.Millisecond,
			// Keep a large linkUpStableDelay by default so any accidental call to pollLinkUp is caught.
			linkUpStableDelay: 250 * time.Millisecond,
			linkDownTimeout:   100 * time.Millisecond,
			Cfg: &pb.LinkTrain{
				UspBdf: proto.String("0000:11:00.0"),
				DspBdf: proto.String("0000:10:01.1"),
			},
		}
	}

	t.Run("retrain waits for prior training, clears BWMGMT via W1C, polls BWMGMT, and skips 100ms delay", func(t *testing.T) {
		saveHooks(t)

		type writeOp struct {
			addr int32
			val  uint16
		}
		var writes []writeOp

		// Simulate DSP initially finishing a prior training (1 read with TRAIN=1, then TRAIN=0),
		// with both BWMGMT and AUTBW initially 1b. After Retrain Link is written:
		//   - Poll 1: stale pre-Recovery L0 read (TRAIN=0, BWMGMT=0) -> must NOT finish yet!
		//   - Poll 2: in Recovery (TRAIN=1, BWMGMT=0) -> must NOT finish yet!
		//   - Poll 3: Recovery exited to L0 (TRAIN=0, BWMGMT=1, DL_ACT=1, Gen5) -> finishes!
		dspSta := pci.ExpLnkStaDLActive | lnkStaSpeedGen5 | pci.ExpLnkStaBWMgmt | lnkStaAutBW
		preReads := 0
		postRetrainReads := 0
		retrainTriggered := false

		pciReadLong = func(_ pci.Dev, addr int32) uint32 {
			if addr == dspCap+pci.ExpLnkCap {
				return pci.ExpLnkCapLBNC
			}
			return 0
		}
		pciReadWord = func(_ pci.Dev, addr int32) uint16 {
			switch addr {
			case dspCap + pci.ExpLnkSta:
				if !retrainTriggered {
					preReads++
					if preReads == 1 {
						return dspSta | pci.ExpLnkStaTrain
					}
					return dspSta
				}
				postRetrainReads++
				switch postRetrainReads {
				case 1:
					// Stale L0 read before LTSSM enters Recovery (BWMGMT=0, TRAIN=0).
					return dspSta
				case 2:
					// Active Recovery (TRAIN=1, BWMGMT=0).
					return dspSta | pci.ExpLnkStaTrain
				default:
					// Completed Recovery (TRAIN=0, BWMGMT=1).
					dspSta |= pci.ExpLnkStaBWMgmt
					return dspSta
				}
			case dspCap + pci.ExpLnkCtl:
				return 0x0440 // Include BWMIE (0x0400) + Common Clock (0x0040) to verify BWMIE masking/restoration.
			case uspCap + pci.ExpLnkSta:
				return pci.ExpLnkStaDLActive | lnkStaSpeedGen5
			default:
				return 0
			}
		}
		pciWriteWord = func(_ pci.Dev, addr int32, val uint16) {
			writes = append(writes, writeOp{addr: addr, val: val})
			switch addr {
			case dspCap + pci.ExpLnkSta:
				// RW1C semantics: writing 1 clears that status bit; writing 0 preserves it.
				dspSta &^= val & (pci.ExpLnkStaBWMgmt | lnkStaAutBW)
			case dspCap + pci.ExpLnkCtl:
				if val&pci.ExpLnkCtlRetrain != 0 {
					retrainTriggered = true
				}
			}
		}

		lt := newLinktest()
		start := time.Now()
		err := lt.retrain()
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("retrain() unexpected error: %v", err)
		}
		if elapsed >= 150*time.Millisecond {
			t.Errorf("retrain() took %v, want < 150ms (must not sleep linkUpStableDelay=%v)", elapsed, lt.linkUpStableDelay)
		}
		wantWrites := []writeOp{
			{addr: dspCap + pci.ExpLnkCtl, val: 0x0040},
			{addr: dspCap + pci.ExpLnkSta, val: pci.ExpLnkStaBWMgmt},
			{addr: dspCap + pci.ExpLnkCtl, val: 0x0040 | pci.ExpLnkCtlRetrain},
			{addr: dspCap + pci.ExpLnkSta, val: pci.ExpLnkStaBWMgmt},
			{addr: dspCap + pci.ExpLnkCtl, val: 0x0440},
		}
		if !slices.Equal(writes, wantWrites) {
			t.Errorf("retrain() writes = %+v, want %+v", writes, wantWrites)
		}
		if dspSta&pci.ExpLnkStaBWMgmt != 0 {
			t.Errorf("retrain() left BWMGMT=1 when restoring BWMIE=1 (dspSta=0x%04x)", dspSta)
		}
		if dspSta&lnkStaAutBW == 0 {
			t.Errorf("retrain() inadvertently cleared RW1C AUTBW bit (dspSta=0x%04x)", dspSta)
		}
		if postRetrainReads < 3 {
			t.Errorf("retrain() polled DSP Link Status %d times after trigger, want >= 3", postRetrainReads)
		}
	})

	t.Run("retrainWithEQ sets Perform Equalization and waits for BWMGMT=1 even if PERFORM_LINK_EQU stays set", func(t *testing.T) {
		saveHooks(t)

		pciFindCapability = func(_ pci.Dev, capID uint16, _ uint32) (int32, error) {
			if capID == pci.ExtCapIDSecPCIE {
				return secExtCap, nil
			}
			return 0, errors.New("unexpected cap lookup")
		}
		pciReadLong = func(_ pci.Dev, addr int32) uint32 {
			if addr == dspCap+pci.ExpLnkCap {
				return pci.ExpLnkCapLBNC
			}
			return 0
		}

		var lnkCtl3 uint16 = 0x0002 // Preserve unrelated bit 1; hardware leaves PERFORM_LINK_EQU set.
		dspSta := pci.ExpLnkStaDLActive | lnkStaSpeedGen5 | pci.ExpLnkStaBWMgmt
		polls := 0
		retrainTriggered := false

		pciReadWord = func(_ pci.Dev, addr int32) uint16 {
			switch addr {
			case secExtCap + pci.SecLnkCtl3:
				return lnkCtl3
			case dspCap + pci.ExpLnkSta:
				if retrainTriggered {
					polls++
					if polls >= 3 {
						dspSta |= pci.ExpLnkStaBWMgmt
					}
				}
				return dspSta
			case dspCap + pci.ExpLnkCtl:
				return 0
			case uspCap + pci.ExpLnkSta:
				return pci.ExpLnkStaDLActive | lnkStaSpeedGen5
			default:
				return 0
			}
		}
		pciWriteWord = func(_ pci.Dev, addr int32, val uint16) {
			switch addr {
			case dspCap + pci.ExpLnkSta:
				dspSta &^= val & pci.ExpLnkStaBWMgmt
			case secExtCap + pci.SecLnkCtl3:
				lnkCtl3 = val
			case dspCap + pci.ExpLnkCtl:
				if val&pci.ExpLnkCtlRetrain != 0 {
					retrainTriggered = true
				} else {
					t.Errorf("retrainWithEQ() unexpected Link Control write 0x%04x when BWMIE=0", val)
				}
			}
		}

		lt := newLinktest()
		start := time.Now()
		if err := lt.retrainWithEQ(); err != nil {
			t.Fatalf("retrainWithEQ() unexpected error: %v", err)
		}
		if elapsed := time.Since(start); elapsed >= 150*time.Millisecond {
			t.Errorf("retrainWithEQ() took %v, want < 150ms", elapsed)
		}
		if lnkCtl3 != (0x0002 | pci.SecLnkCtl3PerformEQ) {
			t.Errorf("retrainWithEQ() lnkCtl3 = 0x%04x, want 0x%04x", lnkCtl3, 0x0002|pci.SecLnkCtl3PerformEQ)
		}
		if polls < 3 {
			t.Errorf("retrainWithEQ() finished after %d polls, want >= 3 (must wait for BWMGMT=1)", polls)
		}
	})

	t.Run("retrainWithEQ returns ErrSecPCIeExtCapNotFound when Secondary PCIe cap is absent", func(t *testing.T) {
		saveHooks(t)
		pciFindCapability = func(pci.Dev, uint16, uint32) (int32, error) {
			return 0, errors.New("cap 0x19 not found")
		}
		err := newLinktest().retrainWithEQ()
		var te *TrainError
		if !errors.As(err, &te) || te.Code != ErrSecPCIeExtCapNotFound {
			t.Errorf("retrainWithEQ() error = %v, want TrainError with ErrSecPCIeExtCapNotFound", err)
		}
	})

	t.Run("retrain falls back to pollLinkUp with linkUpStableDelay when LBNC is not supported", func(t *testing.T) {
		saveHooks(t)

		wroteLnkSta := false
		pciReadLong = func(pci.Dev, int32) uint32 { return 0 } // LBNC = 0
		pciReadWord = func(_ pci.Dev, addr int32) uint16 {
			if addr == dspCap+pci.ExpLnkSta || addr == uspCap+pci.ExpLnkSta {
				return pci.ExpLnkStaDLActive | lnkStaSpeedGen5 // BWMGMT hardwired 0
			}
			return 0
		}
		pciWriteWord = func(_ pci.Dev, addr int32, _ uint16) {
			if addr == dspCap+pci.ExpLnkSta {
				wroteLnkSta = true
			}
		}

		lt := newLinktest()
		lt.linkUpTimeout = 50 * time.Millisecond
		lt.linkUpStableDelay = 20 * time.Millisecond
		start := time.Now()
		if err := lt.retrain(); err != nil {
			t.Fatalf("retrain() without LBNC failed: %v", err)
		}
		if elapsed := time.Since(start); elapsed < lt.linkUpStableDelay {
			t.Errorf("retrain() without LBNC took %v, want >= linkUpStableDelay (%v)", elapsed, lt.linkUpStableDelay)
		}
		if wroteLnkSta {
			t.Errorf("retrain() wrote to Link Status despite LBNC=0")
		}
	})

	t.Run("retrain times out on stuck pre-retrain TRAIN, missing BWMGMT, or speed downgrade", func(t *testing.T) {
		testCases := []struct {
			name       string
			preTrain   bool
			bwMgmtSet  bool
			uspSpeed   uint16
			wantErrSub string
		}{
			{
				name:       "stuck in training before retrain",
				preTrain:   true,
				wantErrSub: "stuck in training before retrain",
			},
			{
				name:       "BWMGMT never asserted",
				bwMgmtSet:  false,
				uspSpeed:   lnkStaSpeedGen5,
				wantErrSub: "BWMGMT=0",
			},
			{
				name:       "USP speed downgrade",
				bwMgmtSet:  true,
				uspSpeed:   lnkStaSpeedGen4,
				wantErrSub: "USP speed downgrade",
			},
		}
		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				saveHooks(t)

				retrainTriggered := false
				pciReadLong = func(pci.Dev, int32) uint32 { return pci.ExpLnkCapLBNC }
				pciReadWord = func(_ pci.Dev, addr int32) uint16 {
					switch addr {
					case dspCap + pci.ExpLnkSta:
						if tc.preTrain {
							return pci.ExpLnkStaDLActive | lnkStaSpeedGen5 | pci.ExpLnkStaTrain
						}
						sta := pci.ExpLnkStaDLActive | lnkStaSpeedGen5
						if retrainTriggered && tc.bwMgmtSet {
							sta |= pci.ExpLnkStaBWMgmt
						}
						return sta
					case uspCap + pci.ExpLnkSta:
						return pci.ExpLnkStaDLActive | tc.uspSpeed
					default:
						return 0
					}
				}
				pciWriteWord = func(_ pci.Dev, addr int32, val uint16) {
					if addr == dspCap+pci.ExpLnkCtl && val&pci.ExpLnkCtlRetrain != 0 {
						retrainTriggered = true
					}
				}

				lt := newLinktest()
				lt.linkUpTimeout = 5 * time.Millisecond
				err := lt.retrain()
				var te *TrainError
				if !errors.As(err, &te) || te.Code != ErrLinkUpTimeout {
					t.Fatalf("retrain() error = %v, want ErrLinkUpTimeout", err)
				}
				if !strings.Contains(te.Message, tc.wantErrSub) {
					t.Errorf("retrain() error message = %q, want substring %q", te.Message, tc.wantErrSub)
				}
			})
		}
	})

	t.Run("reenable preserves linkUpStableDelay settle after DL_Down to DL_Active", func(t *testing.T) {
		saveHooks(t)

		disabled := false
		disabledStaPolls := 0
		pciReadWord = func(_ pci.Dev, addr int32) uint16 {
			switch addr {
			case dspCap + pci.ExpLnkCtl:
				if disabled {
					return pci.ExpLnkCtlDisable
				}
				return 0
			case dspCap + pci.ExpLnkSta:
				if disabled {
					disabledStaPolls++
					if disabledStaPolls == 1 {
						return pci.ExpLnkStaDLActive
					}
					return 0
				}
				return pci.ExpLnkStaDLActive | lnkStaSpeedGen5
			case uspCap + pci.ExpLnkSta:
				if disabled {
					return lnkdownUspLnkSta
				}
				return pci.ExpLnkStaDLActive | lnkStaSpeedGen5
			default:
				return 0
			}
		}
		pciWriteWord = func(_ pci.Dev, addr int32, val uint16) {
			if addr == dspCap+pci.ExpLnkCtl {
				disabled = (val & pci.ExpLnkCtlDisable) != 0
			}
		}

		lt := newLinktest()
		lt.linkUpStableDelay = 25 * time.Millisecond
		start := time.Now()
		if err := lt.reenable(); err != nil {
			t.Fatalf("reenable() unexpected error: %v", err)
		}
		if elapsed := time.Since(start); elapsed < lt.linkUpStableDelay {
			t.Errorf("reenable() took %v, want >= linkUpStableDelay (%v)", elapsed, lt.linkUpStableDelay)
		}
		if disabledStaPolls < 2 {
			t.Errorf("reenable() polled DSP Link Status %d times while disabled, want >= 2", disabledStaPolls)
		}
	})

	t.Run("secondaryBusReset toggles SBR while preserving other Bridge Control bits", func(t *testing.T) {
		origTeardown := Teardownwait
		Teardownwait = 0
		t.Cleanup(func() { Teardownwait = origTeardown })
		testCases := []struct {
			name                string
			orig                uint16
			stuckLow, stuckHigh uint16
			wantWrites          []uint16
			wantReads           int
			wantErr             bool
		}{
			{name: "sets and clears SBR", orig: 0x0002, wantWrites: []uint16{0x0042, 0x0002}, wantReads: 3},
			{name: "clears already-set SBR", orig: 0x0043, wantWrites: []uint16{0x0043, 0x0003}, wantReads: 3},
			{name: "fails if SBR stays low", orig: 0x0003, stuckLow: pci.BridgeCtlBusReset, wantWrites: []uint16{0x0043}, wantReads: 2, wantErr: true},
			{name: "fails if SBR stays high", orig: 0x0003, stuckHigh: pci.BridgeCtlBusReset, wantWrites: []uint16{0x0043, 0x0003}, wantReads: 3, wantErr: true},
		}
		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				saveHooks(t)
				bridgeCtl, bridgeReads := tc.orig, 0
				var bridgeWrites []uint16
				pciReadWord = func(_ pci.Dev, addr int32) uint16 {
					switch addr {
					case pci.RegBridgeCtl:
						bridgeReads++
						return bridgeCtl
					case dspCap + pci.ExpLnkSta, uspCap + pci.ExpLnkSta:
						return pci.ExpLnkStaDLActive | lnkStaSpeedGen5
					default:
						return 0
					}
				}
				pciWriteWord = func(_ pci.Dev, addr int32, val uint16) {
					if addr != pci.RegBridgeCtl {
						t.Errorf("unexpected pciWriteWord(0x%x, 0x%04x)", addr, val)
						return
					}
					bridgeWrites = append(bridgeWrites, val)
					bridgeCtl = (val &^ tc.stuckLow) | tc.stuckHigh
				}
				err := newLinktest().secondaryBusReset()
				var te *TrainError
				if tc.wantErr {
					if !errors.As(err, &te) || te.Code != ErrSetSBRFailed {
						t.Fatalf("secondaryBusReset() error = %v, want ErrSetSBRFailed", err)
					}
				} else if err != nil {
					t.Fatalf("secondaryBusReset() unexpected error: %v", err)
				}
				if !slices.Equal(bridgeWrites, tc.wantWrites) {
					t.Errorf("secondaryBusReset() Bridge Control writes = %#04x, want %#04x", bridgeWrites, tc.wantWrites)
				}
				if bridgeReads != tc.wantReads {
					t.Errorf("secondaryBusReset() read Bridge Control %d times, want %d", bridgeReads, tc.wantReads)
				}
			})
		}
	})
}

func TestLinkNotUpReasons(t *testing.T) {
	const gen5L0 = pci.ExpLnkStaDLActive | 5
	testCases := []struct {
		name  string
		state linkUpState
		want  []string
	}{
		{name: "link up", state: linkUpState{dsplnksta: gen5L0, usplnksta: 5, uspRead: true}},
		{name: "DSP 0xffff", state: linkUpState{dsplnksta: 0xffff}, want: []string{"DSP Link Status is 0xffff"}},
		{name: "stuck in training", state: linkUpState{dsplnksta: gen5L0 | pci.ExpLnkStaTrain}, want: []string{"stuck in training"}},
		{name: "data link not active", state: linkUpState{dsplnksta: 5}, want: []string{"data link not active"}},
		{name: "L0 with unread USP", state: linkUpState{dsplnksta: gen5L0}, want: []string{"USP Link Status unread"}},
		{
			name:  "L0 downgrade with unread USP",
			state: linkUpState{dsplnksta: pci.ExpLnkStaDLActive | 1},
			want:  []string{"speed downgrade (0x1 < 0x5)", "USP Link Status unread"},
		},
		{
			name:  "USP 0xffff",
			state: linkUpState{dsplnksta: gen5L0, usplnksta: lnkdownUspLnkSta, uspRead: true},
			want:  []string{"USP Link Status is 0xffff"},
		},
		{
			name:  "DSP and USP speed downgrade",
			state: linkUpState{dsplnksta: pci.ExpLnkStaDLActive | 3, usplnksta: 1, uspRead: true},
			want:  []string{"speed downgrade (0x3 < 0x5)", "USP speed downgrade (0x1 < 0x5)"},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := linkNotUpReasons(tc.state, 5); !slices.Equal(got, tc.want) {
				t.Errorf("linkNotUpReasons(%+v, 5) = %v, want %v", tc.state, got, tc.want)
			}
		})
	}
}

// TestIsUnreachableRead covers the all-ones classification per field width. The UINT64 case must
// stay false: check() never reads that width, and returning true there would silently suppress a
// real mismatch.
func TestIsUnreachableRead(t *testing.T) {
	testCases := []struct {
		name string
		size pb.LinkTrain_PciConfigField_SizeEnum
		raw  uint32
		want bool
	}{
		{name: "uint8 all ones", size: pb.LinkTrain_PciConfigField_UINT8, raw: 0xff, want: true},
		{name: "uint8 normal", size: pb.LinkTrain_PciConfigField_UINT8, raw: 0x05, want: false},
		{name: "uint16 all ones", size: pb.LinkTrain_PciConfigField_UINT16, raw: 0xffff, want: true},
		{name: "uint16 normal", size: pb.LinkTrain_PciConfigField_UINT16, raw: 0x1105, want: false},
		{name: "uint16 low byte all ones", size: pb.LinkTrain_PciConfigField_UINT16, raw: 0x00ff, want: false},
		{name: "uint32 all ones", size: pb.LinkTrain_PciConfigField_UINT32, raw: 0xffffffff, want: true},
		{name: "uint32 low word all ones", size: pb.LinkTrain_PciConfigField_UINT32, raw: 0x0000ffff, want: false},
		{name: "uint64 is never unreachable", size: pb.LinkTrain_PciConfigField_UINT64, raw: 0xffffffff, want: false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isUnreachableRead(tc.size, tc.raw); got != tc.want {
				t.Errorf("isUnreachableRead(%v, 0x%x) = %v, want %v", tc.size, tc.raw, got, tc.want)
			}
		})
	}
}

// TestCheckClassifiesUnreachableUsp uses two checked fields, Speed and Width, which are both
// 16-bit reads at offset 0x92. An unreachable USP returns 0xffff, which masks to 0x000f against
// the Speed mask and 0x03f0 against the Width mask, so before the guard was added a single
// unanswered read was scored as a simultaneous speed and width mismatch.
func TestCheckClassifiesUnreachableUsp(t *testing.T) {
	origReadWord := pciReadWord
	defer func() { pciReadWord = origReadWord }()

	// check() streams measurement elements on the pass and fail paths, so give it a pipe to write
	// to and drain it in the background.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe() failed: %v", err)
	}
	drained := make(chan struct{})
	go func() {
		io.Copy(io.Discard, r)
		close(drained)
	}()
	OcpInit(w, "test_name", "1.0", "test_cmd")
	defer func() {
		w.Close()
		<-drained
		r.Close()
	}()

	testCases := []struct {
		name string
		read uint16
		want checkResult
	}{
		{name: "gen5 x16 as specified", read: 0x1105, want: checkPass},
		{name: "gen4 downtrain is a real failure", read: 0x1104, want: checkFail},
		{name: "unreachable usp is not a failure", read: 0xffff, want: checkUnreachable},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			stubDspL0Word(tc.read)
			lt := &Linktest{
				dspPCIeCapOffset: 0x40,
				Cfg:              &pb.LinkTrain{UspBdf: proto.String("0000:00:00.0")},
				chks: []*pb.LinkTrain_PciConfigField{
					{
						Name:     "Speed",
						State:    pb.LinkTrain_PciConfigField_S_CHECK,
						Addr:     0x92,
						Size:     pb.LinkTrain_PciConfigField_UINT16,
						Mask:     0x000F,
						Expected: proto.Uint32(0x0005),
					},
					{
						Name:     "Width",
						State:    pb.LinkTrain_PciConfigField_S_CHECK,
						Addr:     0x92,
						Size:     pb.LinkTrain_PciConfigField_UINT16,
						Mask:     0x03F0,
						Expected: proto.Uint32(0x0100),
					},
				},
				seriesID:  []string{"speed", "width"},
				seriesCnt: []int32{0, 0},
			}
			if got := lt.check(t.Context(), 0); got != tc.want {
				t.Errorf("check() with config space reading 0x%04x = %v, want %v", tc.read, got, tc.want)
			}
		})
	}
}

// TestCheckDoesNotEmitMeasurementsWhenUnreachable guards the reason check() returns early rather
// than recording the all-ones value: the measurement series carries a strict EQUAL validator, so
// emitting a known-meaningless value would fail the test through a different path.
func TestCheckDoesNotEmitMeasurementsWhenUnreachable(t *testing.T) {
	origReadWord := pciReadWord
	defer func() { pciReadWord = origReadWord }()
	stubDspL0Word(0xffff)

	lt := &Linktest{
		dspPCIeCapOffset: 0x40,
		Cfg:              &pb.LinkTrain{UspBdf: proto.String("0000:00:00.0")},
		chks: []*pb.LinkTrain_PciConfigField{
			{
				Name:     "Speed",
				State:    pb.LinkTrain_PciConfigField_S_CHECK,
				Addr:     0x92,
				Size:     pb.LinkTrain_PciConfigField_UINT16,
				Mask:     0x000F,
				Expected: proto.Uint32(0x0005),
			},
		},
		seriesID:  []string{"speed"},
		seriesCnt: []int32{0},
	}

	// No OcpInit here on purpose: if check() tried to emit an artifact it would write to a stale
	// or nil pipe rather than returning early.
	if got := lt.check(t.Context(), 0); got != checkUnreachable {
		t.Fatalf("check() = %v, want %v", got, checkUnreachable)
	}
	if lt.seriesCnt[0] != 0 {
		t.Errorf("check() advanced seriesCnt to %d, want 0; no measurement should be recorded for an unreachable USP", lt.seriesCnt[0])
	}
	if lt.chks[0].State != pb.LinkTrain_PciConfigField_S_CHECK {
		t.Errorf("check() set field state to %v, want it left at S_CHECK; an unreachable read is not evidence about the field", lt.chks[0].State)
	}
}

// TestIsLinkDown covers the error-side classification of an unresponsive device. trainLoop uses
// this to end the run when the training method already determined the device was not answering,
// which is the common path: pollLinkUp now reports ErrLinkDown rather than ErrLinkUpTimeout when
// the Link Status stays all ones.
//
// The nil and typed-nil cases pin the two guards in isLinkDown. errors.As handles a plain nil
// error itself, but a nil *TrainError carried in a non-nil error interface does match errors.As,
// so the explicit te != nil check is what keeps that from reporting a link down.
func TestIsLinkDown(t *testing.T) {
	testCases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "typed nil TrainError", err: (*TrainError)(nil), want: false},
		{name: "link down", err: &TrainError{Code: ErrLinkDown}, want: true},
		{name: "link up timeout is not link down", err: &TrainError{Code: ErrLinkUpTimeout}, want: false},
		{name: "speed mismatch is not link down", err: &TrainError{Code: ErrDspUspSpeedMismatch}, want: false},
		{name: "disable timeout is not link down", err: &TrainError{Code: ErrDisableTimeout}, want: false},
		{name: "non TrainError", err: errors.New("some other error"), want: false},
		{name: "wrapped link down", err: fmt.Errorf("wrapped: %w", &TrainError{Code: ErrLinkDown}), want: true},
		{
			name: "link down joined after another TrainError",
			err:  errors.Join(&TrainError{Code: ErrLinkUpTimeout}, fmt.Errorf("restore: %w", &TrainError{Code: ErrLinkDown})),
			want: true,
		},
		{
			name: "joined errors without link down",
			err:  errors.Join(&TrainError{Code: ErrLinkUpTimeout}, errors.New("other")),
			want: false,
		},
		{name: "joined typed nil TrainError", err: errors.Join((*TrainError)(nil), errors.New("other")), want: false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isLinkDown(tc.err); got != tc.want {
				t.Errorf("isLinkDown(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// TestLinkDownSkipsFieldCheck pins the invariant the fix depends on. needFieldCheck gates whether
// trainLoop calls check() after a training error. ErrLinkUpTimeout must keep returning true, since
// a link that came up downtrained is exactly the defect LTT exists to catch, while ErrLinkDown must
// return false so an unanswered config space read is never compared against the spec.
func TestLinkDownSkipsFieldCheck(t *testing.T) {
	if needFieldCheck(&TrainError{Code: ErrLinkDown}) {
		t.Error("needFieldCheck(ErrLinkDown) = true, want false; an all-ones read is not a measurement of the link")
	}
	if !needFieldCheck(&TrainError{Code: ErrLinkUpTimeout}) {
		t.Error("needFieldCheck(ErrLinkUpTimeout) = false, want true; a downtrained link still needs the field check")
	}
	if err := errors.Join(&TrainError{Code: ErrLinkUpTimeout}, &TrainError{Code: ErrLinkDown}); needFieldCheck(err) {
		t.Errorf("needFieldCheck(%v) = true, want false; a link down anywhere in the tree skips the field check", err)
	}
}

// fakeSpeedStepLink models the Link Status of both ends of a link whose DSP Target Link Speed is
// stepped by speedStep. Each Retrain Link write makes the DSP report `stale` reads of the old state,
// then `training` reads with Link Training set, then L0 at the new speed.
type fakeSpeedStepLink struct {
	lnkctl       uint16
	lnkctl2      uint16
	secCapOffset int32  // Non-zero exposes Secondary PCIe Extended Capability (0x0019).
	lnkctl3      uint16 // Link Control 3 Register at secCapOffset + 0x04.
	autoClearEQ  bool   // Clears bit 0 of lnkctl3 on retrain when target >= 3.
	dspLnkCap2   uint32
	uspLnkCap2   uint32
	dspLnkCap    uint32
	uspLnkCap    uint32
	stale        int
	training     int
	// refuse lists Target Link Speeds that the link fails to reach: a retrain leaves the speed as is.
	refuse     map[uint16]bool
	uspAllOnes bool
	// dropOnRetrain takes the link down on the first retrain: the DSP reports DL_Down and the USP
	// stops responding.
	dropOnRetrain bool
	down          bool

	speed      uint16   // Current Link Speed once the queued reads are consumed.
	queue      []uint16 // DSP Link Status values to return before reaching speed.
	lastDspSta uint16

	tlsWrites         []uint16 // Values written to the DSP's Link Control 2 Register.
	lnkctl3Writes     []uint16 // Values written to the DSP's Link Control 3 Register.
	retrainEQ         []bool   // Perform Equalization bit observed on each Retrain Link write.
	retrains          int
	secCapLookups     int
	otherWrites       []int32 // Addresses of any other writes.
	constDsp          uint16  // If non-zero, DSP Link Status always returns this value.
	dspReads          int     // Total DSP Link Status reads.
	uspReads          int     // Total USP Link Status reads.
	uspMidRetrain     int     // USP Link Status reads while the last DSP read showed Link Training.
	lnkctl3MidRetrain int     // Link Control 3 writes while the last DSP read showed Link Training.

	dspFlags       uint16   // DSP PCIe Capabilities Register (+0x02).
	uspFlags       uint16   // USP PCIe Capabilities Register (+0x02).
	dspDevCap2     uint32   // DSP Device Capabilities 2 Register (+0x24).
	uspDevCap2     uint32   // USP Device Capabilities 2 Register (+0x24).
	dspDevCtl2     uint16   // DSP Device Control 2 Register (+0x28).
	uspDevCtl2     uint16   // USP Device Control 2 Register (+0x28).
	dspDevCtl2RO   bool     // Ignores writes to DSP DevCtl2 (RO/rejected write).
	uspDevCtl2RO   bool     // Ignores writes to USP DevCtl2 (RO/rejected write).
	devCtl2Writes  []string // Ordered DevCtl2 writes ("DSP:XXXX" / "USP:XXXX").
	pollDSPDevCtl2 []uint16 // DSP DevCtl2 observed while DSP LnkSta reports Link Training.
	retrainDevCtl2 []string // "DSP:XXXX/USP:XXXX" observed on each Retrain Link write.
}

const (
	fakeDspCap = int32(0x80)
	fakeUspCap = int32(0x40)
	fakeSecCap = int32(0x180)
)

func (f *fakeSpeedStepLink) install(t *testing.T) {
	t.Helper()
	origReadWord, origReadLong, origWriteWord, origFindCap := pciReadWord, pciReadLong, pciWriteWord, pciFindCapability
	t.Cleanup(func() {
		pciReadWord, pciReadLong, pciWriteWord, pciFindCapability = origReadWord, origReadLong, origWriteWord, origFindCap
	})
	pciFindCapability = func(_ pci.Dev, capID uint16, capType uint32) (int32, error) {
		if capID == pci.ExtCapIDSecPCIE && capType == pci.CapTypeExtended {
			f.secCapLookups++
			if f.secCapOffset != 0 {
				return f.secCapOffset, nil
			}
			return 0, errors.New("not found")
		}
		return 0, fmt.Errorf("unexpected cap lookup 0x%x (type %d)", capID, capType)
	}
	recordUspRead := func() {
		f.uspReads++
		if f.lastDspSta&pci.ExpLnkStaTrain != 0 {
			f.uspMidRetrain++
		}
	}
	pciReadLong = func(_ pci.Dev, addr int32) uint32 {
		switch addr {
		case fakeDspCap + pci.ExpDevCap2:
			return f.dspDevCap2
		case fakeUspCap + pci.ExpDevCap2:
			recordUspRead()
			return f.uspDevCap2
		case fakeDspCap + pci.ExpLnkCap2:
			return f.dspLnkCap2
		case fakeUspCap + pci.ExpLnkCap2:
			recordUspRead()
			return f.uspLnkCap2
		case fakeDspCap + pci.ExpLnkCap:
			return f.dspLnkCap
		case fakeUspCap + pci.ExpLnkCap:
			recordUspRead()
			return f.uspLnkCap
		}
		return 0
	}
	pciReadWord = func(_ pci.Dev, addr int32) uint16 {
		switch addr {
		case pci.RegVendorID:
			recordUspRead()
			if f.uspAllOnes || f.down {
				return 0xffff
			}
			return 0x1ae0
		case fakeDspCap + pci.ExpFlags:
			return f.dspFlags
		case fakeUspCap + pci.ExpFlags:
			recordUspRead()
			return f.uspFlags
		case fakeDspCap + pci.ExpDevCtl2:
			return f.dspDevCtl2
		case fakeUspCap + pci.ExpDevCtl2:
			recordUspRead()
			return f.uspDevCtl2
		case fakeDspCap + pci.ExpLnkCtl:
			return f.lnkctl
		case fakeDspCap + pci.ExpLnkCtl2:
			return f.lnkctl2
		case f.secCapOffset + pci.SecLnkCtl3:
			if f.secCapOffset != 0 {
				return f.lnkctl3
			}
		case fakeDspCap + pci.ExpLnkSta:
			f.dspReads++
			if f.constDsp != 0 {
				f.lastDspSta = f.constDsp
				return f.constDsp
			}
			if f.down {
				f.lastDspSta = 0
				return 0
			}
			f.lastDspSta = pci.ExpLnkStaDLActive | f.speed
			if len(f.queue) > 0 {
				f.lastDspSta, f.queue = f.queue[0], f.queue[1:]
			}
			if f.lastDspSta&pci.ExpLnkStaTrain != 0 {
				f.pollDSPDevCtl2 = append(f.pollDSPDevCtl2, f.dspDevCtl2)
			}
			return f.lastDspSta
		case fakeUspCap + pci.ExpLnkSta:
			recordUspRead()
			if f.uspAllOnes || f.down {
				return 0xffff
			}
			return pci.ExpLnkStaDLActive | f.speed
		}
		return 0
	}
	pciWriteWord = func(_ pci.Dev, addr int32, val uint16) {
		switch addr {
		case fakeDspCap + pci.ExpDevCtl2:
			f.devCtl2Writes = append(f.devCtl2Writes, fmt.Sprintf("DSP:%04x", val))
			if !f.dspDevCtl2RO {
				f.dspDevCtl2 = val
			}
		case fakeUspCap + pci.ExpDevCtl2:
			f.devCtl2Writes = append(f.devCtl2Writes, fmt.Sprintf("USP:%04x", val))
			if !f.uspDevCtl2RO {
				f.uspDevCtl2 = val
			}
		case fakeDspCap + pci.ExpLnkCtl2:
			f.lnkctl2 = val
			f.tlsWrites = append(f.tlsWrites, val)
		case f.secCapOffset + pci.SecLnkCtl3:
			if f.secCapOffset == 0 {
				f.otherWrites = append(f.otherWrites, addr)
				return
			}
			if f.lastDspSta&pci.ExpLnkStaTrain != 0 {
				f.lnkctl3MidRetrain++
			}
			f.lnkctl3 = val
			f.lnkctl3Writes = append(f.lnkctl3Writes, val)
		case fakeDspCap + pci.ExpLnkCtl:
			if val&pci.ExpLnkCtlRetrain == 0 {
				f.otherWrites = append(f.otherWrites, addr)
				return
			}
			f.lnkctl = val &^ pci.ExpLnkCtlRetrain
			f.retrains++
			f.retrainEQ = append(f.retrainEQ, f.lnkctl3&pci.SecLnkCtl3PerformEQ != 0)
			f.retrainDevCtl2 = append(f.retrainDevCtl2, fmt.Sprintf("%04x/%04x", f.dspDevCtl2, f.uspDevCtl2))
			if f.dropOnRetrain {
				f.down = true
			}
			old := pci.ExpLnkStaDLActive | f.speed
			for i := 0; i < f.stale; i++ {
				f.queue = append(f.queue, old)
			}
			for i := 0; i < f.training; i++ {
				f.queue = append(f.queue, old|pci.ExpLnkStaTrain)
			}
			tls := f.lnkctl2 & pci.ExpLnkCtl2TargetSpeedMask
			if f.autoClearEQ && tls >= 3 {
				f.lnkctl3 &^= pci.SecLnkCtl3PerformEQ
			}
			if !f.refuse[tls] {
				f.speed = tls
			}
		default:
			f.otherWrites = append(f.otherWrites, addr)
		}
	}
}

func newSpeedStepLinktest(steps ...int32) *Linktest {
	return &Linktest{
		uspPCIeCapOffset:       fakeUspCap,
		dspPCIeCapOffset:       fakeDspCap,
		initialSpeed:           5,
		linkStatusPollInterval: 1 * time.Millisecond,
		linkUpTimeout:          100 * time.Millisecond,
		// Large, so that an accidental pollLinkUp settle sleep is caught by the elapsed time checks.
		linkUpStableDelay: 250 * time.Millisecond,
		linkDownTimeout:   100 * time.Millisecond,
		speedStepTimeout:  20 * time.Millisecond,
		Cfg: &pb.LinkTrain{
			UspBdf:    proto.String("0000:02:00.0"),
			DspBdf:    proto.String("0000:01:01.0"),
			Method:    pb.LinkTrain_M_SPEED_STEP,
			SpeedStep: &pb.LinkTrain_SpeedStepConfig{Speeds: steps, PerformEq: proto.Bool(false)},
		},
	}
}

// newGen5FakeLink returns a fake Gen5 link whose DSP Link Control 2 Register has Target Link Speed
// 5 and an unrelated bit (Hardware Autonomous Speed Disable, 0x20) that must be preserved.
func newGen5FakeLink(t *testing.T) *fakeSpeedStepLink {
	f := &fakeSpeedStepLink{
		lnkctl:     0x0040, // Common Clock Configuration, must be preserved.
		lnkctl2:    0x0025,
		dspLnkCap2: 0x3e, // 2.5 to 32.0 GT/s.
		uspLnkCap2: 0x3e,
		speed:      5,
	}
	f.install(t)
	return f
}

func TestSpeedStep(t *testing.T) {
	t.Run("steps through every speed, preserves other bits and restores Link Control 2", func(t *testing.T) {
		f := newGen5FakeLink(t)
		f.stale = 1
		f.training = 2
		lt := newSpeedStepLinktest(1, 3, 4, 5)
		start := time.Now()
		if err := lt.speedStep(); err != nil {
			t.Fatalf("speedStep() unexpected error: %v", err)
		}
		if elapsed := time.Since(start); elapsed >= lt.linkUpStableDelay {
			t.Errorf("speedStep() took %v, want < %v (no settle sleep with DL up)", elapsed, lt.linkUpStableDelay)
		}
		wantTLS := []uint16{0x0021, 0x0023, 0x0024, 0x0025, 0x0025}
		if !slices.Equal(f.tlsWrites, wantTLS) {
			t.Errorf("speedStep() Link Control 2 writes = %#04x, want %#04x", f.tlsWrites, wantTLS)
		}
		if f.lnkctl != 0x0040 {
			t.Errorf("speedStep() left Link Control = %#04x, want the original 0x0040", f.lnkctl)
		}
		if f.retrains != 4 {
			t.Errorf("speedStep() issued %d retrains, want 4 (one per step, none to restore)", f.retrains)
		}
		if len(f.otherWrites) != 0 || f.secCapLookups != 0 {
			t.Errorf("speedStep() wrote other=%#x, secCapLookups=%d, want only DSP LnkCtl/LnkCtl2 and no 0x0019 lookup",
				f.otherWrites, f.secCapLookups)
		}
		if f.uspMidRetrain != 0 {
			t.Errorf("speedStep() read USP Link Status %d times while the DSP was in training, want 0", f.uspMidRetrain)
		}
		if f.speed != 5 {
			t.Errorf("speedStep() left the link at speed %d, want 5", f.speed)
		}
	})

	t.Run("passes when the retrain completes before the first read", func(t *testing.T) {
		f := newGen5FakeLink(t)
		lt := newSpeedStepLinktest(1, 3, 4, 5)
		if err := lt.speedStep(); err != nil {
			t.Fatalf("speedStep() unexpected error: %v", err)
		}
		if f.retrains != 4 {
			t.Errorf("speedStep() issued %d retrains, want 4", f.retrains)
		}
	})

	t.Run("times out on a speed the link does not reach, then restores the starting speed", func(t *testing.T) {
		f := newGen5FakeLink(t)
		f.training = 1
		f.refuse = map[uint16]bool{3: true}
		lt := newSpeedStepLinktest(1, 3, 4, 5)
		err := lt.speedStep()
		var te *TrainError
		if !errors.As(err, &te) || te.Code != ErrLinkUpTimeout {
			t.Fatalf("speedStep() error = %v, want ErrLinkUpTimeout", err)
		}
		if !strings.Contains(te.Message, "DSP speed 0x1, want 0x3") {
			t.Errorf("speedStep() error message = %q, want it to name the speed mismatch", te.Message)
		}
		if f.lnkctl != 0x0040 {
			t.Errorf("speedStep() left Link Control = %#04x, want the original 0x0040", f.lnkctl)
		}
		if f.lnkctl2 != 0x0025 {
			t.Errorf("speedStep() left Link Control 2 = %#04x, want the original 0x0025", f.lnkctl2)
		}
		// Retrains: to Gen1, to Gen3 (refused), and one more to restore Gen5.
		if f.retrains != 3 {
			t.Errorf("speedStep() issued %d retrains, want 3", f.retrains)
		}
		if f.speed != 5 {
			t.Errorf("speedStep() left the link at speed %d, want 5", f.speed)
		}
	})

	t.Run("reports ErrLinkDown when the USP stops responding", func(t *testing.T) {
		f := newGen5FakeLink(t)
		f.uspAllOnes = true
		lt := newSpeedStepLinktest(1, 5)
		err := lt.speedStep()
		if !isLinkDown(err) {
			t.Errorf("speedStep() error = %v, want ErrLinkDown", err)
		}
		if f.lnkctl2 != 0x0025 {
			t.Errorf("speedStep() left Link Control 2 = %#04x, want the original 0x0025", f.lnkctl2)
		}
		if f.retrains != 1 {
			t.Errorf("speedStep() issued %d retrains, want 1 (no restore retrain on a down link)", f.retrains)
		}
	})

	t.Run("reports ErrLinkDown when the link drops, without waiting to restore it", func(t *testing.T) {
		f := newGen5FakeLink(t)
		f.dropOnRetrain = true
		lt := newSpeedStepLinktest(1, 3, 4, 5)
		start := time.Now()
		err := lt.speedStep()
		elapsed := time.Since(start)
		var te *TrainError
		if !errors.As(err, &te) || te.Code != ErrLinkDown {
			t.Fatalf("speedStep() error = %v, want ErrLinkDown", err)
		}
		if !strings.Contains(te.Message, "data link not active") {
			t.Errorf("speedStep() error message = %q, want it to say the data link is not active", te.Message)
		}
		if f.lnkctl2 != 0x0025 {
			t.Errorf("speedStep() left Link Control 2 = %#04x, want the original 0x0025", f.lnkctl2)
		}
		if f.retrains != 1 {
			t.Errorf("speedStep() issued %d retrains, want 1 (no restore retrain on a down link)", f.retrains)
		}
		if elapsed >= lt.linkUpTimeout {
			t.Errorf("speedStep() took %v, want < linkUpTimeout (%v): it must not poll a down link to restore it", elapsed, lt.linkUpTimeout)
		}
	})

	t.Run("reports ErrLinkDown found while restoring the speed", func(t *testing.T) {
		f := newGen5FakeLink(t)
		f.refuse = map[uint16]bool{3: true}
		lt := newSpeedStepLinktest(1, 3, 4, 5)
		// The USP stops responding once the Gen3 step has timed out.
		origReadWord := pciReadWord
		pciReadWord = func(dev pci.Dev, addr int32) uint16 {
			if addr == fakeUspCap+pci.ExpLnkSta && f.retrains == 2 && f.lnkctl2 == 0x0025 {
				return 0xffff
			}
			return origReadWord(dev, addr)
		}
		err := lt.speedStep()
		if !isLinkDown(err) {
			t.Errorf("speedStep() error = %v, want ErrLinkDown in the tree", err)
		}
		if needFieldCheck(err) {
			t.Errorf("needFieldCheck(%v) = true, want false", err)
		}
		if f.retrains != 2 {
			t.Errorf("speedStep() issued %d retrains, want 2 (no restore retrain on a down link)", f.retrains)
		}
	})

	t.Run("reports a restore failure", func(t *testing.T) {
		f := newGen5FakeLink(t)
		f.refuse = map[uint16]bool{5: true}
		lt := newSpeedStepLinktest(1, 3, 4, 5)
		lt.linkUpTimeout = 15 * time.Millisecond
		err := lt.speedStep()
		if err == nil || !strings.Contains(err.Error(), "failed to restore the link speed") {
			t.Errorf("speedStep() error = %v, want a restore failure", err)
		}
		if err == nil || !strings.Contains(err.Error(), "DSP speed 0x4, want >= 0x5") {
			t.Errorf("speedStep() error = %v, want restore timeout message to format >= startSpeed", err)
		}
		var te *TrainError
		if !errors.As(err, &te) || te.Code != ErrLinkUpTimeout {
			t.Errorf("speedStep() error = %v, want ErrLinkUpTimeout first", err)
		}
	})

	t.Run("restores to a speed above startSpeed when the link began downtrained", func(t *testing.T) {
		f := newGen5FakeLink(t)
		f.speed = 4 // Downtrained at Gen4 while Link Control 2 still targets Gen5 (0x0025).
		f.refuse = map[uint16]bool{3: true}
		lt := newSpeedStepLinktest(1, 3, 5)
		lt.initialSpeed = 4
		err := lt.speedStep()
		if err != nil && strings.Contains(err.Error(), "failed to restore the link speed") {
			t.Errorf("speedStep() error = %v, want restore to accept Gen5 >= startSpeed Gen4", err)
		}
		if f.speed != 5 {
			t.Errorf("speedStep() left the link at speed %d, want 5", f.speed)
		}
	})

	t.Run("reports a restore failure without retraining when the DSP is stuck in training during restore", func(t *testing.T) {
		f := newGen5FakeLink(t)
		f.refuse = map[uint16]bool{1: true}
		lt := newSpeedStepLinktest(1, 5)
		lt.linkUpTimeout = 15 * time.Millisecond
		// Once Link Control 2 is restored to 0x0025 after the failed step, the DSP stays stuck
		// with Link Training set while reporting Current Link Speed 5 (== startSpeed).
		origReadWord := pciReadWord
		pciReadWord = func(dev pci.Dev, addr int32) uint16 {
			if addr == fakeDspCap+pci.ExpLnkSta && f.retrains == 1 && f.lnkctl2 == 0x0025 {
				return pci.ExpLnkStaDLActive | pci.ExpLnkStaTrain | 5
			}
			return origReadWord(dev, addr)
		}
		err := lt.speedStep()
		if err == nil || !strings.Contains(err.Error(), "failed to restore the link speed") {
			t.Fatalf("speedStep() error = %v, want a restore failure when DSP stays in training", err)
		}
		if !strings.Contains(err.Error(), "stuck in training before retrain") {
			t.Errorf("speedStep() error = %v, want pollNotTraining timeout reason", err)
		}
		if f.retrains != 1 {
			t.Errorf("speedStep() issued %d retrains, want 1 (must not retrain while Link Training is 1b)", f.retrains)
		}
	})

	t.Run("returns ErrLinkUpTimeout before writing when the DSP starts stuck in training", func(t *testing.T) {
		f := newGen5FakeLink(t)
		origReadWord := pciReadWord
		pciReadWord = func(dev pci.Dev, addr int32) uint16 {
			if addr == fakeDspCap+pci.ExpLnkSta {
				return pci.ExpLnkStaDLActive | pci.ExpLnkStaTrain | 5
			}
			return origReadWord(dev, addr)
		}
		lt := newSpeedStepLinktest(1, 5)
		lt.linkUpTimeout = 15 * time.Millisecond
		err := lt.speedStep()
		var te *TrainError
		if !errors.As(err, &te) || te.Code != ErrLinkUpTimeout {
			t.Fatalf("speedStep() error = %v, want ErrLinkUpTimeout", err)
		}
		if !strings.Contains(te.Message, "stuck in training before retrain") {
			t.Errorf("speedStep() error message = %q, want pollNotTraining timeout reason", te.Message)
		}
		if len(f.tlsWrites) != 0 || f.retrains != 0 || len(f.otherWrites) != 0 {
			t.Errorf("speedStep() wrote config space (TLS %#04x, %d retrains, other %#x), want no writes",
				f.tlsWrites, f.retrains, f.otherWrites)
		}
	})

	t.Run("returns ErrLinkUpTimeout when the DSP re-enters training before a later step", func(t *testing.T) {
		f := newGen5FakeLink(t)
		origReadWord := pciReadWord
		step1Settled := false
		pciReadWord = func(dev pci.Dev, addr int32) uint16 {
			if addr == fakeUspCap+pci.ExpLnkSta && f.retrains == 1 {
				step1Settled = true
			}
			if addr == fakeDspCap+pci.ExpLnkSta && step1Settled && f.lnkctl2 == 0x0021 {
				return pci.ExpLnkStaDLActive | pci.ExpLnkStaTrain | 1
			}
			return origReadWord(dev, addr)
		}
		lt := newSpeedStepLinktest(1, 3, 5)
		lt.linkUpTimeout = 15 * time.Millisecond
		err := lt.speedStep()
		var te *TrainError
		if !errors.As(err, &te) || te.Code != ErrLinkUpTimeout {
			t.Fatalf("speedStep() error = %v, want ErrLinkUpTimeout", err)
		}
		if !strings.Contains(te.Message, "stuck in training before retrain") {
			t.Errorf("speedStep() error message = %q, want pollNotTraining timeout reason", te.Message)
		}
		// Retrains: step 1 to Gen1, then restore back to Gen5 (step 2 never wrote Retrain Link).
		if f.retrains != 2 {
			t.Errorf("speedStep() issued %d retrains, want 2", f.retrains)
		}
		if f.speed != 5 {
			t.Errorf("speedStep() left the link at speed %d, want 5", f.speed)
		}
	})

	t.Run("times out when the DSP reaches the target speed but the USP reports another speed", func(t *testing.T) {
		f := newGen5FakeLink(t)
		origReadWord := pciReadWord
		pciReadWord = func(dev pci.Dev, addr int32) uint16 {
			if addr == fakeUspCap+pci.ExpLnkSta && f.lnkctl2 == 0x0021 {
				return pci.ExpLnkStaDLActive | 5
			}
			return origReadWord(dev, addr)
		}
		lt := newSpeedStepLinktest(1, 5)
		err := lt.speedStep()
		var te *TrainError
		if !errors.As(err, &te) || te.Code != ErrLinkUpTimeout {
			t.Fatalf("speedStep() error = %v, want ErrLinkUpTimeout", err)
		}
		if !strings.Contains(te.Message, "USP speed 0x5, want 0x1") {
			t.Errorf("speedStep() error message = %q, want USP speed mismatch", te.Message)
		}
	})

	t.Run("skips a step that is not in both Supported Link Speeds Vectors", func(t *testing.T) {
		f := newGen5FakeLink(t)
		f.uspLnkCap2 = 0x1e // Up to 16.0 GT/s, so the Gen5 step is skipped.
		lt := newSpeedStepLinktest(1, 6, 3, 4, 5)
		if err := lt.speedStep(); err != nil {
			t.Fatalf("speedStep() unexpected error: %v", err)
		}
		// Gen6 is in neither vector and Gen5 is not in the USP's, so only Gen1, Gen3 and Gen4 are
		// stepped, and the restore retrains back to Gen5.
		wantTLS := []uint16{0x0021, 0x0023, 0x0024, 0x0025}
		if !slices.Equal(f.tlsWrites, wantTLS) {
			t.Errorf("speedStep() Link Control 2 writes = %#04x, want %#04x", f.tlsWrites, wantTLS)
		}
		if f.retrains != 4 {
			t.Errorf("speedStep() issued %d retrains, want 4 (3 steps and 1 restore)", f.retrains)
		}
	})

	testCases := []struct {
		name       string
		steps      []int32
		dspLnkCap2 uint32
		dspLnkCap  uint32
		wantCode   TrainErrorCode
		wantErrSub string
	}{
		{
			name:       "no step in both Supported Link Speeds Vectors",
			steps:      []int32{6, 7},
			dspLnkCap2: 0x3e,
			wantCode:   ErrInvalidSpeedStep,
			wantErrSub: "none of the speed steps [6 7] is supported by both ends of the link",
		},
		{
			name:       "DSP without a Supported Link Speeds Vector, even with a Max Link Speed",
			steps:      []int32{1, 3, 4, 5},
			dspLnkCap:  0x4, // Max Link Speed 16.0 GT/s, which is no longer used.
			wantCode:   ErrNoSupportedLinkSpeeds,
			wantErrSub: "has no Supported Link Speeds Vector",
		},
		{
			name:       "first step at the current speed",
			steps:      []int32{5, 4},
			dspLnkCap2: 0x3e,
			wantCode:   ErrInvalidSpeedStep,
			wantErrSub: "does not change the link speed 0x5",
		},
		{
			name:       "step at the previous speed once an unsupported step between them is skipped",
			steps:      []int32{3, 6, 3},
			dspLnkCap2: 0x3e,
			wantCode:   ErrInvalidSpeedStep,
			wantErrSub: "speed step 0x3 does not change the link speed 0x3",
		},
	}
	for _, tc := range testCases {
		t.Run("rejects before writing: "+tc.name, func(t *testing.T) {
			f := newGen5FakeLink(t)
			f.dspLnkCap2 = tc.dspLnkCap2
			f.dspLnkCap = tc.dspLnkCap
			err := newSpeedStepLinktest(tc.steps...).speedStep()
			var te *TrainError
			if !errors.As(err, &te) || te.Code != tc.wantCode {
				t.Fatalf("speedStep() error = %v, want %v", err, tc.wantCode)
			}
			if !strings.Contains(te.Message, tc.wantErrSub) {
				t.Errorf("speedStep() error message = %q, want substring %q", te.Message, tc.wantErrSub)
			}
			if len(f.tlsWrites) != 0 || f.retrains != 0 || len(f.otherWrites) != 0 {
				t.Errorf("speedStep() wrote config space (TLS %#04x, %d retrains, other %#x), want no writes",
					f.tlsWrites, f.retrains, f.otherWrites)
			}
		})
	}
}

func TestSpeedStepPerformEQ(t *testing.T) {
	newEQLink := func(t *testing.T, orig uint16, autoClear bool) *fakeSpeedStepLink {
		t.Helper()
		f := newGen5FakeLink(t)
		f.secCapOffset = fakeSecCap
		f.lnkctl3 = orig
		f.autoClearEQ = autoClear
		return f
	}
	newEQLT := func(performEQ *bool, steps ...int32) *Linktest {
		lt := newSpeedStepLinktest(steps...)
		lt.Cfg.SpeedStep.PerformEq = performEQ
		return lt
	}

	seqCases := []struct {
		name            string
		performEQ       *bool
		steps           []int32
		autoClear       bool
		wantRetrainEQ   []bool
		wantLnkCtl3W    []uint16
		wantFinalLnkCtl uint16
	}{
		{
			name:            "unset defaults to true",
			performEQ:       nil,
			steps:           []int32{1, 3, 4, 5},
			autoClear:       true,
			wantRetrainEQ:   []bool{false, true, true, true},
			wantLnkCtl3W:    []uint16{0x0003, 0x0003, 0x0003},
			wantFinalLnkCtl: 0x0002,
		},
		{
			name:            "1-3-4-5 with perform_eq true preserves bit 1",
			performEQ:       proto.Bool(true),
			steps:           []int32{1, 3, 4, 5},
			autoClear:       true,
			wantRetrainEQ:   []bool{false, true, true, true},
			wantLnkCtl3W:    []uint16{0x0003, 0x0003, 0x0003},
			wantFinalLnkCtl: 0x0002,
		},
		{
			name:            "3-4-5 sets EQ on downshift and upshifts",
			performEQ:       proto.Bool(true),
			steps:           []int32{3, 4, 5},
			autoClear:       true,
			wantRetrainEQ:   []bool{true, true, true},
			wantLnkCtl3W:    []uint16{0x0003, 0x0003, 0x0003},
			wantFinalLnkCtl: 0x0002,
		},
		{
			name:            "3-1-5 clears sticky bit 0 before < 3 and restores on exit",
			performEQ:       proto.Bool(true),
			steps:           []int32{3, 1, 5},
			autoClear:       false,
			wantRetrainEQ:   []bool{true, false, true},
			wantLnkCtl3W:    []uint16{0x0003, 0x0002, 0x0003, 0x0002},
			wantFinalLnkCtl: 0x0002,
		},
	}
	for _, tc := range seqCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newEQLink(t, 0x0002, tc.autoClear)
			if err := newEQLT(tc.performEQ, tc.steps...).speedStep(); err != nil {
				t.Fatalf("speedStep() unexpected error: %v", err)
			}
			if f.secCapLookups != 1 {
				t.Errorf("secCapLookups = %d, want 1", f.secCapLookups)
			}
			if !slices.Equal(f.retrainEQ, tc.wantRetrainEQ) {
				t.Errorf("retrainEQ = %v, want %v", f.retrainEQ, tc.wantRetrainEQ)
			}
			if !slices.Equal(f.lnkctl3Writes, tc.wantLnkCtl3W) {
				t.Errorf("lnkctl3Writes = %#04x, want %#04x", f.lnkctl3Writes, tc.wantLnkCtl3W)
			}
			if f.lnkctl3 != tc.wantFinalLnkCtl {
				t.Errorf("final lnkctl3 = %#04x, want %#04x", f.lnkctl3, tc.wantFinalLnkCtl)
			}
		})
	}

	t.Run("reuses cached 0x0019 offset across speedStep iterations", func(t *testing.T) {
		f := newEQLink(t, 0x0002, true)
		lt := newEQLT(proto.Bool(true), 1, 3, 5)
		for i := range 2 {
			if err := lt.speedStep(); err != nil {
				t.Fatalf("speedStep() iter %d unexpected error: %v", i, err)
			}
		}
		if f.secCapLookups != 1 {
			t.Errorf("secCapLookups = %d after 2 iterations, want 1", f.secCapLookups)
		}
	})

	t.Run("skips 0x0019 lookup when post-SLSV steps are all < 3", func(t *testing.T) {
		f := newGen5FakeLink(t)
		f.speed, f.dspLnkCap2, f.uspLnkCap2 = 2, 0x06, 0x06
		if err := newEQLT(proto.Bool(true), 1, 3).speedStep(); err != nil {
			t.Fatalf("speedStep() unexpected error: %v", err)
		}
		if f.secCapLookups != 0 {
			t.Errorf("secCapLookups = %d, want 0", f.secCapLookups)
		}
	})

	t.Run("missing 0x0019 fails fast with zero writes", func(t *testing.T) {
		f := newGen5FakeLink(t)
		err := newEQLT(proto.Bool(true), 1, 3, 4, 5).speedStep()
		if !errors.Is(err, &TrainError{Code: ErrSecPCIeExtCapNotFound}) {
			t.Fatalf("speedStep() error = %v, want ErrSecPCIeExtCapNotFound", err)
		}
		if len(f.tlsWrites) != 0 || f.retrains != 0 || len(f.lnkctl3Writes) != 0 || len(f.otherWrites) != 0 {
			t.Errorf("wrote config space (tls=%#04x retrains=%d lnkctl3=%#04x other=%#x), want none",
				f.tlsWrites, f.retrains, f.lnkctl3Writes, f.otherWrites)
		}
	})

	t.Run("pre-existing bit 0 cleared after pollNotTraining before restore retrain and restored on exit", func(t *testing.T) {
		f := newEQLink(t, 0x0003, false)
		f.refuse = map[uint16]bool{4: true}
		origReadWord := pciReadWord
		trainPolls := 0
		pciReadWord = func(dev pci.Dev, addr int32) uint16 {
			if addr == fakeDspCap+pci.ExpLnkSta && f.retrains == 2 && f.lnkctl2 == 0x0025 && trainPolls < 2 {
				trainPolls++
				f.lastDspSta = pci.ExpLnkStaDLActive | pci.ExpLnkStaTrain | 3
				return f.lastDspSta
			}
			return origReadWord(dev, addr)
		}
		if err := newEQLT(proto.Bool(true), 3, 4, 5).speedStep(); err == nil {
			t.Fatal("speedStep() = nil, want error on refused Gen4")
		}
		if trainPolls != 2 {
			t.Errorf("trainPolls = %d, want 2", trainPolls)
		}
		if f.lnkctl3MidRetrain != 0 {
			t.Errorf("lnkctl3MidRetrain = %d, want 0 (must clear after pollNotTraining)", f.lnkctl3MidRetrain)
		}
		if want := []bool{true, true, false}; !slices.Equal(f.retrainEQ, want) {
			t.Errorf("retrainEQ = %v, want %v", f.retrainEQ, want)
		}
		if want := []uint16{0x0003, 0x0003, 0x0002, 0x0003}; !slices.Equal(f.lnkctl3Writes, want) {
			t.Errorf("lnkctl3Writes = %#04x, want %#04x", f.lnkctl3Writes, want)
		}
		if f.lnkctl3 != 0x0003 {
			t.Errorf("final lnkctl3 = %#04x, want 0x0003", f.lnkctl3)
		}
	})

	t.Run("origLnkctl3 0xffff fails with no writes", func(t *testing.T) {
		f := newEQLink(t, 0xffff, false)
		err := newEQLT(proto.Bool(true), 3, 4, 5).speedStep()
		if !isLinkDown(err) {
			t.Fatalf("speedStep() error = %v, want ErrLinkDown", err)
		}
		if len(f.tlsWrites) != 0 || f.retrains != 0 || len(f.lnkctl3Writes) != 0 || len(f.otherWrites) != 0 {
			t.Errorf("wrote config space (tls=%#04x retrains=%d lnkctl3=%#04x other=%#x), want none",
				f.tlsWrites, f.retrains, f.lnkctl3Writes, f.otherWrites)
		}
	})

	t.Run("ErrLinkDown restores original bit 0 and preserves unrelated bits", func(t *testing.T) {
		f := newEQLink(t, 0x0002, false)
		f.dropOnRetrain = true
		origWriteWord := pciWriteWord
		pciWriteWord = func(dev pci.Dev, addr int32, val uint16) {
			origWriteWord(dev, addr, val)
			if addr == fakeDspCap+pci.ExpLnkCtl && f.retrains == 1 {
				f.lnkctl3 |= 0x0100 // Unrelated bit flipped mid-run must be preserved on restore.
			}
		}
		err := newEQLT(proto.Bool(true), 3, 5).speedStep()
		if !isLinkDown(err) {
			t.Fatalf("speedStep() error = %v, want ErrLinkDown", err)
		}
		if f.retrains != 1 {
			t.Errorf("retrains = %d, want 1", f.retrains)
		}
		if f.lnkctl3 != 0x0102 {
			t.Errorf("final lnkctl3 = %#04x, want 0x0102", f.lnkctl3)
		}
	})

	t.Run("skips restore write when lnkctl3 becomes 0xffff mid-run", func(t *testing.T) {
		f := newEQLink(t, 0x0002, false)
		f.dropOnRetrain = true
		origWriteWord := pciWriteWord
		pciWriteWord = func(dev pci.Dev, addr int32, val uint16) {
			origWriteWord(dev, addr, val)
			if addr == fakeDspCap+pci.ExpLnkCtl && f.retrains == 1 {
				f.lnkctl3 = 0xffff
			}
		}
		if err := newEQLT(proto.Bool(true), 3, 5).speedStep(); !isLinkDown(err) {
			t.Fatalf("speedStep() error = %v, want ErrLinkDown", err)
		}
		if want := []uint16{0x0003}; !slices.Equal(f.lnkctl3Writes, want) {
			t.Errorf("lnkctl3Writes = %#04x, want %#04x (no write on 0xffff)", f.lnkctl3Writes, want)
		}
	})

	t.Run("lnkctl3 0xffff before step retrain returns ErrLinkDown without retraining", func(t *testing.T) {
		f := newEQLink(t, 0x0002, false)
		origWriteWord := pciWriteWord
		pciWriteWord = func(dev pci.Dev, addr int32, val uint16) {
			origWriteWord(dev, addr, val)
			if addr == fakeDspCap+pci.ExpLnkCtl2 && val == 0x0023 {
				f.lnkctl3 = 0xffff
			}
		}
		if err := newEQLT(proto.Bool(true), 3, 5).speedStep(); !isLinkDown(err) {
			t.Fatalf("speedStep() error = %v, want ErrLinkDown", err)
		}
		if f.retrains != 0 || len(f.lnkctl3Writes) != 0 {
			t.Errorf("retrains = %d, lnkctl3Writes = %#04x, want 0 and none", f.retrains, f.lnkctl3Writes)
		}
	})

	t.Run("lnkctl3 0xffff before restore retrain returns ErrLinkDown without restore retrain", func(t *testing.T) {
		f := newEQLink(t, 0x0002, false)
		f.refuse = map[uint16]bool{4: true}
		origWriteWord := pciWriteWord
		pciWriteWord = func(dev pci.Dev, addr int32, val uint16) {
			origWriteWord(dev, addr, val)
			if addr == fakeDspCap+pci.ExpLnkCtl2 && f.retrains == 2 && val == 0x0025 {
				f.lnkctl3 = 0xffff
			}
		}
		err := newEQLT(proto.Bool(true), 3, 4, 5).speedStep()
		if err == nil || !strings.Contains(err.Error(), "failed to restore the link speed") || !isLinkDown(err) {
			t.Fatalf("speedStep() error = %v, want restore ErrLinkDown", err)
		}
		if f.retrains != 2 {
			t.Errorf("retrains = %d, want 2 (no restore retrain on 0xffff)", f.retrains)
		}
	})
}

func TestSupportedLinkSpeeds(t *testing.T) {
	testCases := []struct {
		name    string
		lnkCap2 uint32
		want    []int32
	}{
		{name: "vector up to 32.0 GT/s ignores reserved bit 0 and other fields", lnkCap2: 0x8000013f, want: []int32{1, 2, 3, 4, 5}},
		{name: "vector up to 64.0 GT/s", lnkCap2: 0x7e, want: []int32{1, 2, 3, 4, 5, 6}},
		{name: "a speed above 64.0 GT/s needs no code change", lnkCap2: 0xfe, want: []int32{1, 2, 3, 4, 5, 6, 7}},
		{name: "sparse vector", lnkCap2: 0x2a, want: []int32{1, 3, 5}},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeSpeedStepLink{dspLnkCap2: tc.lnkCap2}
			f.install(t)
			got, err := supportedLinkSpeeds(pci.Dev{}, fakeDspCap)
			if err != nil {
				t.Fatalf("supportedLinkSpeeds() unexpected error: %v", err)
			}
			if gotSpeeds := slices.Sorted(maps.Keys(got)); !slices.Equal(gotSpeeds, tc.want) {
				t.Errorf("supportedLinkSpeeds() = %v, want %v", gotSpeeds, tc.want)
			}
		})
	}

	t.Run("no vector is an error, even with a Max Link Speed", func(t *testing.T) {
		f := &fakeSpeedStepLink{dspLnkCap2: 0x01, dspLnkCap: 0x00400083} // Only reserved bit 0.
		f.install(t)
		got, err := supportedLinkSpeeds(pci.Dev{}, fakeDspCap)
		var te *TrainError
		if !errors.As(err, &te) || te.Code != ErrNoSupportedLinkSpeeds {
			t.Fatalf("supportedLinkSpeeds() = %v, %v, want ErrNoSupportedLinkSpeeds", got, err)
		}
		if !strings.Contains(te.Message, "0x00000001") {
			t.Errorf("supportedLinkSpeeds() error message = %q, want it to show Link Capabilities 2", te.Message)
		}
	})
}

func TestValidateSpeedSteps(t *testing.T) {
	testCases := []struct {
		name       string
		cfg        *pb.LinkTrain
		wantErrSub string // Empty means no error.
	}{
		{
			name: "speed step with steps",
			cfg: &pb.LinkTrain{
				Method:    pb.LinkTrain_M_SPEED_STEP,
				SpeedStep: &pb.LinkTrain_SpeedStepConfig{Speeds: []int32{1, 3, 4, 5}, TimeoutMs: 50},
			},
		},
		{
			name: "other method without speed_step",
			cfg:  &pb.LinkTrain{Method: pb.LinkTrain_M_REENABLE},
		},
		{
			name:       "speed step without speed_step",
			cfg:        &pb.LinkTrain{Method: pb.LinkTrain_M_SPEED_STEP},
			wantErrSub: "requires speed_step.speeds",
		},
		{
			name:       "speed step with empty speeds",
			cfg:        &pb.LinkTrain{Method: pb.LinkTrain_M_SPEED_STEP, SpeedStep: &pb.LinkTrain_SpeedStepConfig{}},
			wantErrSub: "requires speed_step.speeds",
		},
		{
			name: "negative timeout_ms",
			cfg: &pb.LinkTrain{
				Method:    pb.LinkTrain_M_SPEED_STEP,
				SpeedStep: &pb.LinkTrain_SpeedStepConfig{Speeds: []int32{1, 5}, TimeoutMs: -1},
			},
			wantErrSub: "speed_step.timeout_ms = -1 must not be negative",
		},
		{
			name: "step 0",
			cfg: &pb.LinkTrain{
				Method:    pb.LinkTrain_M_SPEED_STEP,
				SpeedStep: &pb.LinkTrain_SpeedStepConfig{Speeds: []int32{1, 0}},
			},
			wantErrSub: "speed_step.speeds[1] = 0 is not a Target Link Speed",
		},
		{
			name: "negative step",
			cfg: &pb.LinkTrain{
				Method:    pb.LinkTrain_M_SPEED_STEP,
				SpeedStep: &pb.LinkTrain_SpeedStepConfig{Speeds: []int32{-1}},
			},
			wantErrSub: "speed_step.speeds[0] = -1 is not a Target Link Speed",
		},
		{
			name: "step above 64.0 GT/s is left to the Supported Link Speeds Vector",
			cfg: &pb.LinkTrain{
				Method:    pb.LinkTrain_M_SPEED_STEP,
				SpeedStep: &pb.LinkTrain_SpeedStepConfig{Speeds: []int32{7}},
			},
		},
		{
			name: "repeated step",
			cfg: &pb.LinkTrain{
				Method:    pb.LinkTrain_M_SPEED_STEP,
				SpeedStep: &pb.LinkTrain_SpeedStepConfig{Speeds: []int32{1, 3, 3, 5}},
			},
			wantErrSub: "speed_step.speeds[2] = 3 repeats the previous step",
		},
		{
			name: "speed_step with another method",
			cfg: &pb.LinkTrain{
				Method:    pb.LinkTrain_M_RETRAIN_WITH_EQ,
				SpeedStep: &pb.LinkTrain_SpeedStepConfig{Speeds: []int32{1, 5}},
			},
			wantErrSub: "speed_step is only used by M_SPEED_STEP, not M_RETRAIN_WITH_EQ",
		},
		{
			name: "empty speed_step message with another method",
			cfg: &pb.LinkTrain{
				Method:    pb.LinkTrain_M_RETRAIN_DEFAULT,
				SpeedStep: &pb.LinkTrain_SpeedStepConfig{},
			},
			wantErrSub: "speed_step is only used by M_SPEED_STEP",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateSpeedSteps(tc.cfg)
			if tc.wantErrSub == "" {
				if err != nil {
					t.Errorf("validateSpeedSteps(%v) = %v, want nil", tc.cfg, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErrSub) {
				t.Errorf("validateSpeedSteps(%v) = %v, want an error containing %q", tc.cfg, err, tc.wantErrSub)
			}
		})
	}
}

func TestLinkTrainRejectsInvalidSpeedSteps(t *testing.T) {
	oldPciScanDevices := pciScanDevices
	defer func() { pciScanDevices = oldPciScanDevices }()
	pciScanDevices = func() pci.Dev {
		t.Error("LinkTrain() scanned the PCI devices despite invalid speed_step")
		return pci.Dev{}
	}
	cfg := &pb.LinkTrain{
		LinkTarget: &pb.PcieLinkTarget{AllLinks: proto.Bool(true)},
		Method:     pb.LinkTrain_M_SPEED_STEP,
	}
	if _, err := LinkTrain(cfg); err == nil || !strings.Contains(err.Error(), "speed_step") {
		t.Errorf("LinkTrain(%v) = %v, want a speed_step error", cfg, err)
	}
}

func TestSpeedStepTimeout(t *testing.T) {
	testCases := []struct {
		name string
		cfg  *pb.LinkTrain
		want time.Duration
	}{
		{name: "unset speed_step defaults to EQ timeout", cfg: &pb.LinkTrain{}, want: defaultSpeedStepEQTimeout},
		{name: "unset perform_eq defaults to EQ timeout", cfg: &pb.LinkTrain{SpeedStep: &pb.LinkTrain_SpeedStepConfig{}}, want: defaultSpeedStepEQTimeout},
		{name: "perform_eq true defaults to EQ timeout", cfg: &pb.LinkTrain{SpeedStep: &pb.LinkTrain_SpeedStepConfig{PerformEq: proto.Bool(true)}}, want: defaultSpeedStepEQTimeout},
		{name: "perform_eq false defaults to non-EQ timeout", cfg: &pb.LinkTrain{SpeedStep: &pb.LinkTrain_SpeedStepConfig{PerformEq: proto.Bool(false)}}, want: defaultSpeedStepTimeout},
		{name: "explicit timeout honored when perform_eq unset", cfg: &pb.LinkTrain{SpeedStep: &pb.LinkTrain_SpeedStepConfig{TimeoutMs: 250}}, want: 250 * time.Millisecond},
		{name: "explicit timeout below default honored when perform_eq true", cfg: &pb.LinkTrain{SpeedStep: &pb.LinkTrain_SpeedStepConfig{PerformEq: proto.Bool(true), TimeoutMs: 50}}, want: 50 * time.Millisecond},
		{name: "explicit timeout honored when perform_eq false", cfg: &pb.LinkTrain{SpeedStep: &pb.LinkTrain_SpeedStepConfig{PerformEq: proto.Bool(false), TimeoutMs: 250}}, want: 250 * time.Millisecond},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := speedStepTimeout(tc.cfg); got != tc.want {
				t.Errorf("speedStepTimeout(%v) = %v, want %v", tc.cfg, got, tc.want)
			}
		})
	}
}

// TestInvalidSpeedStepSkipsFieldCheck pins that an untrainable speed step, which is rejected before
// the link is touched, is not scored by comparing the fields against the spec.
func TestInvalidSpeedStepSkipsFieldCheck(t *testing.T) {
	if needFieldCheck(&TrainError{Code: ErrInvalidSpeedStep}) {
		t.Error("needFieldCheck(ErrInvalidSpeedStep) = true, want false")
	}
	if needFieldCheck(&TrainError{Code: ErrNoSupportedLinkSpeeds}) {
		t.Error("needFieldCheck(ErrNoSupportedLinkSpeeds) = true, want false")
	}
}

func TestTrainErrorIs(t *testing.T) {
	testCases := []struct {
		name   string
		err    error
		target error
		want   bool
	}{
		{name: "same code, different message", err: &TrainError{Code: ErrLinkDown, Message: "a"}, target: &TrainError{Code: ErrLinkDown}, want: true},
		{name: "different code", err: &TrainError{Code: ErrLinkUpTimeout}, target: &TrainError{Code: ErrLinkDown}, want: false},
		{name: "non TrainError target", err: &TrainError{Code: ErrLinkDown}, target: errors.New("link down"), want: false},
		{name: "nil TrainError target", err: &TrainError{Code: ErrLinkDown}, target: (*TrainError)(nil), want: false},
		{name: "found after another TrainError in a join", err: errors.Join(&TrainError{Code: ErrLinkUpTimeout}, &TrainError{Code: ErrLinkDown}), target: &TrainError{Code: ErrLinkDown}, want: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := errors.Is(tc.err, tc.target); got != tc.want {
				t.Errorf("errors.Is(%v, %v) = %v, want %v", tc.err, tc.target, got, tc.want)
			}
		})
	}
}

func TestRetrainWithEQCachesSecPCIeCap(t *testing.T) {
	const (
		uspCap    = int32(0x40)
		dspCap    = int32(0x80)
		secExtCap = int32(0x200)
	)
	origReadWord, origReadLong, origWriteWord, origFindCap := pciReadWord, pciReadLong, pciWriteWord, pciFindCapability
	t.Cleanup(func() {
		pciReadWord, pciReadLong, pciWriteWord, pciFindCapability = origReadWord, origReadLong, origWriteWord, origFindCap
	})

	calls := 0
	failLookup := true
	pciFindCapability = func(_ pci.Dev, capID uint16, capType uint32) (int32, error) {
		calls++
		if failLookup {
			return 0, errors.New("lookup failed")
		}
		if capID != pci.ExtCapIDSecPCIE || capType != pci.CapTypeExtended {
			return 0, fmt.Errorf("unexpected lookup (%#x, %d)", capID, capType)
		}
		return secExtCap, nil
	}
	dspSta := uint16(pci.ExpLnkStaDLActive | 5)
	eqWrites := 0
	pciReadLong = func(_ pci.Dev, addr int32) uint32 {
		if addr == dspCap+pci.ExpLnkCap {
			return pci.ExpLnkCapLBNC
		}
		return 0
	}
	pciReadWord = func(_ pci.Dev, addr int32) uint16 {
		if addr == dspCap+pci.ExpLnkSta {
			return dspSta
		}
		if addr == uspCap+pci.ExpLnkSta {
			return pci.ExpLnkStaDLActive | 5
		}
		return 0
	}
	pciWriteWord = func(_ pci.Dev, addr int32, val uint16) {
		switch addr {
		case secExtCap + pci.SecLnkCtl3:
			if val&pci.SecLnkCtl3PerformEQ != 0 {
				eqWrites++
			}
		case dspCap + pci.ExpLnkSta:
			dspSta &^= val & pci.ExpLnkStaBWMgmt
		case dspCap + pci.ExpLnkCtl:
			if val&pci.ExpLnkCtlRetrain != 0 {
				dspSta |= pci.ExpLnkStaBWMgmt
			}
		}
	}

	lt := &Linktest{
		uspPCIeCapOffset:       uspCap,
		dspPCIeCapOffset:       dspCap,
		initialSpeed:           5,
		linkStatusPollInterval: time.Millisecond,
		linkUpTimeout:          100 * time.Millisecond,
		Cfg:                    &pb.LinkTrain{UspBdf: proto.String("0000:11:00.0"), DspBdf: proto.String("0000:10:01.1")},
	}
	var te *TrainError
	if err := lt.retrainLink(true); !errors.As(err, &te) || te.Code != ErrSecPCIeExtCapNotFound {
		t.Fatalf("first retrainLink(true) error = %v, want ErrSecPCIeExtCapNotFound", err)
	}
	failLookup = false
	if err := lt.retrainLink(true); err != nil {
		t.Fatalf("second retrainLink(true) error = %v, want nil", err)
	}
	failLookup = true
	if err := lt.retrainLink(true); err != nil {
		t.Fatalf("third retrainLink(true) error = %v, want nil", err)
	}
	if calls != 2 || eqWrites != 2 {
		t.Errorf("calls=%d, eqWrites=%d, want 2, 2", calls, eqWrites)
	}
}

func newOCPTestLink(t *testing.T) (*fakeSpeedStepLink, string) {
	t.Helper()
	ocpFile, err := os.CreateTemp(t.TempDir(), "ocp-*.jsonl")
	if err != nil {
		t.Fatalf("os.CreateTemp(): %v", err)
	}
	origPipe, origStart := ocpPipe, testRunStart
	t.Cleanup(func() {
		ocpPipe = origPipe
		testRunStart = origStart
		ocpFile.Close()
	})
	OcpInit(ocpFile, "test", "0", "test")
	return newGen5FakeLink(t), ocpFile.Name()
}

func stubLinkTrainEnv(t *testing.T, links []*Linktest) {
	t.Helper()
	origScan := pciScanDevices
	origValid := pciDevValid
	origLinks := getLinks
	origStart := ocpTestRunStart
	origLts := Lts
	origEnd := testRunEnd
	t.Cleanup(func() {
		pciScanDevices = origScan
		pciDevValid = origValid
		getLinks = origLinks
		ocpTestRunStart = origStart
		Lts = origLts
		testRunEnd = origEnd
	})
	pciScanDevices = func() pci.Dev { return pci.Dev{} }
	pciDevValid = func(pci.Dev) bool { return true }
	getLinks = func(pci.Dev, *pb.LinkTrain) ([]*Linktest, error) { return links, nil }
	ocpTestRunStart = func(*pb.LinkTrain) {
		testRunEnd = &ocppb.TestRunEnd{
			Status: ocppb.TestRunEnd_UNKNOWN,
			Result: ocppb.TestRunEnd_NOT_APPLICABLE,
		}
	}
}

func speedStepRunCfg() *pb.LinkTrain {
	return &pb.LinkTrain{
		LinkTarget: &pb.PcieLinkTarget{AllLinks: proto.Bool(true)},
		Method:     pb.LinkTrain_M_SPEED_STEP,
		SpeedStep:  &pb.LinkTrain_SpeedStepConfig{Speeds: []int32{3, 5}},
	}
}

type parsedOCPArtifact struct {
	TestStepArtifact struct {
		Diagnosis struct {
			Type    string
			Verdict string
		}
		TestStepEnd struct {
			Status string
		}
	}
	TestRunArtifact struct {
		TestRunEnd struct {
			Status string
			Result string
		}
	}
}

func parseOCPArtifacts(t *testing.T, path string) []parsedOCPArtifact {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("os.ReadFile(%q): %v", path, err)
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil
	}
	var out []parsedOCPArtifact
	for _, line := range strings.Split(trimmed, "\n") {
		var a parsedOCPArtifact
		if err := json.Unmarshal([]byte(line), &a); err != nil {
			t.Fatalf("json.Unmarshal(%q): %v", line, err)
		}
		out = append(out, a)
	}
	return out
}

const (
	signalHelperEnv  = "LTT_SIGNAL_UNWIND_HELPER"
	signalReadyEnv   = "LTT_SIGNAL_READY_FILE"
	signalCleanupEnv = "LTT_SIGNAL_CLEANUP_FILE"
	signalFlushedEnv = "LTT_SIGNAL_FLUSHED_FILE"
)

func TestRunWithSignalUnwindHelper(t *testing.T) {
	if os.Getenv(signalHelperEnv) == "" {
		return
	}
	readyPath := os.Getenv(signalReadyEnv)
	cleanupPath := os.Getenv(signalCleanupEnv)
	flushedPath := os.Getenv(signalFlushedEnv)

	// Clear any test-harness SIGINT/SIGTERM handler so the subprocess matches
	// a standalone binary starting with default signal dispositions.
	signal.Reset(syscall.SIGINT, syscall.SIGTERM)

	flush := func() {
		_ = os.WriteFile(flushedPath, []byte("flushed"), 0644)
	}
	err := RunWithSignalUnwind(flush, func(ctx context.Context) error {
		if err := os.WriteFile(readyPath, []byte("ready"), 0644); err != nil {
			return err
		}
		<-ctx.Done()
		if err := os.WriteFile(cleanupPath, []byte("restored"), 0644); err != nil {
			return err
		}
		return ctx.Err()
	})
	t.Fatalf("RunWithSignalUnwind unexpectedly returned: %v", err)
}

func TestRunWithSignalUnwind(t *testing.T) {
	t.Run("normal return", func(t *testing.T) {
		origNotify, origStop := signalNotify, signalStop
		t.Cleanup(func() { signalNotify, signalStop = origNotify, origStop })
		stopped, flushed := false, false
		signalNotify = func(chan<- os.Signal, ...os.Signal) {}
		signalStop = func(chan<- os.Signal) { stopped = true }
		var gotCtx context.Context
		if err := RunWithSignalUnwind(func() { flushed = true }, func(ctx context.Context) error {
			gotCtx = ctx
			return nil
		}); err != nil {
			t.Errorf("RunWithSignalUnwind(nil) = %v, want nil", err)
		}
		if flushed || !stopped || !errors.Is(gotCtx.Err(), context.Canceled) {
			t.Errorf("flushed=%v stopped=%v ctx.Err=%v, want false, true, context.Canceled", flushed, stopped, gotCtx.Err())
		}
	})

	t.Run("non-signal error propagates without re-raise", func(t *testing.T) {
		for _, wantErr := range []error{errors.New("boom"), context.Canceled} {
			if err := RunWithSignalUnwind(nil, func(context.Context) error { return wantErr }); !errors.Is(err, wantErr) {
				t.Errorf("RunWithSignalUnwind(%v) = %v, want %v", wantErr, err, wantErr)
			}
		}
	})

	errOther := errors.New("other")
	for _, tc := range []struct {
		name, flushTag string
		sig, wantSig   syscall.Signal
		fnErr, wantErr error
		wantEvents     []string
	}{
		{name: "SIGTERM with flush", sig: syscall.SIGTERM, flushTag: "flush", wantErr: context.Canceled, wantSig: syscall.SIGTERM, wantEvents: []string{"stop", "unwind", "stop", "flush", "reset", "kill"}},
		{name: "SIGINT with nil flush", sig: syscall.SIGINT, wantErr: context.Canceled, wantSig: syscall.SIGINT, wantEvents: []string{"stop", "unwind", "stop", "reset", "kill"}},
		{name: "non-canceled error skips reraise", sig: syscall.SIGTERM, flushTag: "flush", fnErr: errOther, wantErr: errOther, wantEvents: []string{"stop", "unwind", "stop"}},
	} {
		t.Run("in-process "+tc.name, func(t *testing.T) {
			origNotify, origStop, origReset, origKill := signalNotify, signalStop, signalReset, signalKill
			t.Cleanup(func() { signalNotify, signalStop, signalReset, signalKill = origNotify, origStop, origReset, origKill })
			var ch chan<- os.Signal
			var events []string
			var gotNotify, gotReset []os.Signal
			var gotPID int
			var gotKillSig syscall.Signal
			signalNotify = func(c chan<- os.Signal, sig ...os.Signal) { ch, gotNotify = c, sig }
			signalStop = func(chan<- os.Signal) { events = append(events, "stop") }
			signalReset = func(sig ...os.Signal) { gotReset = sig; events = append(events, "reset") }
			signalKill = func(pid int, sig syscall.Signal) error {
				gotPID, gotKillSig = pid, sig
				events = append(events, "kill")
				return errors.New("intercepted")
			}
			var flush func()
			if tc.flushTag != "" {
				flush = func() { events = append(events, tc.flushTag) }
			}
			err := RunWithSignalUnwind(flush, func(ctx context.Context) error {
				ch <- tc.sig
				<-ctx.Done()
				events = append(events, "unwind")
				if tc.fnErr != nil {
					return tc.fnErr
				}
				return ctx.Err()
			})
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("RunWithSignalUnwind() = %v, want %v", err, tc.wantErr)
			}
			if diff := cmp.Diff([]os.Signal{syscall.SIGINT, syscall.SIGTERM}, gotNotify); diff != "" {
				t.Errorf("signalNotify sigs diff (-want +got):\n%s", diff)
			}
			if tc.wantSig != 0 && (gotPID != os.Getpid() || gotKillSig != tc.wantSig || !slices.Equal(gotReset, []os.Signal{tc.wantSig})) {
				t.Errorf("reset=%v kill=(%d, %v), want [%v] (%d, %v)", gotReset, gotPID, gotKillSig, tc.wantSig, os.Getpid(), tc.wantSig)
			}
			if diff := cmp.Diff(tc.wantEvents, events); diff != "" {
				t.Errorf("events diff (-want +got):\n%s", diff)
			}
		})
	}

	for _, tc := range []struct {
		name string
		sig  syscall.Signal
	}{
		{name: "SIGINT", sig: syscall.SIGINT},
		{name: "SIGTERM", sig: syscall.SIGTERM},
	} {
		t.Run("re-raises "+tc.name+" with WIFSIGNALED after unwind", func(t *testing.T) {
			dir := t.TempDir()
			readyPath, cleanupPath, flushedPath := filepath.Join(dir, "ready"), filepath.Join(dir, "cleanup"), filepath.Join(dir, "flushed")
			cmd := exec.Command(os.Args[0], "-test.run=^TestRunWithSignalUnwindHelper$")
			cmd.Env = append(os.Environ(),
				signalHelperEnv+"=1",
				signalReadyEnv+"="+readyPath,
				signalCleanupEnv+"="+cleanupPath,
				signalFlushedEnv+"="+flushedPath,
			)
			if err := cmd.Start(); err != nil {
				t.Fatalf("cmd.Start(): %v", err)
			}

			deadline := time.Now().Add(5 * time.Second)
			for _, err := os.Stat(readyPath); err != nil; _, err = os.Stat(readyPath) {
				if time.Now().After(deadline) {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
					t.Fatalf("helper never created ready file %q", readyPath)
				}
				time.Sleep(5 * time.Millisecond)
			}

			if err := syscall.Kill(cmd.Process.Pid, tc.sig); err != nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
				t.Fatalf("syscall.Kill(%d, %v): %v", cmd.Process.Pid, tc.sig, err)
			}

			waitErr := cmd.Wait()
			var exitErr *exec.ExitError
			if !errors.As(waitErr, &exitErr) {
				t.Fatalf("cmd.Wait() = %v, want *exec.ExitError", waitErr)
			}
			ws, ok := exitErr.Sys().(syscall.WaitStatus)
			if !ok {
				t.Fatalf("exitErr.Sys() = %T, want syscall.WaitStatus", exitErr.Sys())
			}
			if !ws.Signaled() || ws.Signal() != tc.sig {
				t.Errorf("WaitStatus: Signaled=%v Signal=%v ExitStatus=%d, want Signaled=true Signal=%v",
					ws.Signaled(), ws.Signal(), ws.ExitStatus(), tc.sig)
			}
			if got, err := os.ReadFile(cleanupPath); err != nil || string(got) != "restored" {
				t.Errorf("cleanup file = (%q, %v), want (%q, nil)", string(got), err, "restored")
			}
			if gotFlush, err := os.ReadFile(flushedPath); err != nil || string(gotFlush) != "flushed" {
				t.Errorf("flush file = (%q, %v), want (%q, nil)", string(gotFlush), err, "flushed")
			}
		})
	}
}

func TestRunContextCancellation(t *testing.T) {
	t.Run("pre-canceled ctx returns Canceled before pciScanDevices and ocpTestRunStart", func(t *testing.T) {
		canceled, cancel := context.WithCancel(t.Context())
		cancel()

		origScan, origStart := pciScanDevices, ocpTestRunStart
		t.Cleanup(func() {
			pciScanDevices = origScan
			ocpTestRunStart = origStart
		})
		pciScanDevices = func() pci.Dev {
			t.Error("pciScanDevices called on pre-canceled ctx")
			return pci.Dev{}
		}
		ocpTestRunStart = func(*pb.LinkTrain) {
			t.Error("ocpTestRunStart called on pre-canceled ctx")
		}

		pass, err := RunContext(canceled, speedStepRunCfg())
		if pass || !errors.Is(err, context.Canceled) {
			t.Errorf("RunContext(canceled) = (%v, %v), want (false, context.Canceled)", pass, err)
		}
	})

	t.Run("mid-run cancel before failure emits ERROR/NOT_APPLICABLE without Diagnosis", func(t *testing.T) {
		f, ocpPath := newOCPTestLink(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		origWrite := pciWriteWord
		pciWriteWord = func(d pci.Dev, a int32, v uint16) {
			origWrite(d, a, v)
			if a == fakeDspCap+pci.ExpLnkCtl && f.retrains == 2 {
				cancel()
			}
		}

		lt1 := newSpeedStepLinktest(3, 5)
		lt1.Cfg.Iterations = 5
		lt1.Cfg.Parallel = proto.Bool(false)
		lt2 := newSpeedStepLinktest(3, 5)
		lt2.Cfg.Iterations = 5
		lt2.Cfg.Parallel = proto.Bool(false)
		stubLinkTrainEnv(t, []*Linktest{lt1, lt2})

		pass, err := RunContext(ctx, speedStepRunCfg())
		if pass || !errors.Is(err, context.Canceled) {
			t.Fatalf("RunContext() = (%v, %v), want (false, context.Canceled)", pass, err)
		}
		if lt1.Cfg.GetPassCount() != 1 || lt2.Cfg.GetPassCount() != 0 {
			t.Errorf("PassCount = (%d, %d), want (1, 0)", lt1.Cfg.GetPassCount(), lt2.Cfg.GetPassCount())
		}

		var stepErr, runErr bool
		for _, a := range parseOCPArtifacts(t, ocpPath) {
			if a.TestStepArtifact.Diagnosis.Type != "" || a.TestStepArtifact.Diagnosis.Verdict != "" {
				t.Errorf("unexpected Diagnosis on clean cancel: %+v", a.TestStepArtifact.Diagnosis)
			}
			if r := a.TestRunArtifact.TestRunEnd.Result; r != "" && r != "NOT_APPLICABLE" {
				t.Errorf("TestRunEnd.Result on cancel = %q, want empty or NOT_APPLICABLE", r)
			}
			stepErr = stepErr || a.TestStepArtifact.TestStepEnd.Status == "ERROR"
			runErr = runErr || a.TestRunArtifact.TestRunEnd.Status == "ERROR"
		}
		if !stepErr || !runErr {
			t.Errorf("OCP status: TestStepEnd_ERROR=%v TestRunEnd_ERROR=%v, want both true", stepErr, runErr)
		}
	})

	t.Run("mid-run cancel after failure emits Diagnosis_FAIL with ERROR status", func(t *testing.T) {
		f, ocpPath := newOCPTestLink(t)
		f.refuse = map[uint16]bool{3: true}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		origWrite := pciWriteWord
		pciWriteWord = func(d pci.Dev, a int32, v uint16) {
			origWrite(d, a, v)
			if a == fakeDspCap+pci.ExpLnkCtl && f.retrains == 1 {
				cancel()
			}
		}

		lt := newSpeedStepLinktest(3, 5)
		lt.Cfg.Iterations = 5
		lt.Cfg.Continue = proto.Bool(true)
		lt.Cfg.Parallel = proto.Bool(false)
		stubLinkTrainEnv(t, []*Linktest{lt})

		pass, err := RunContext(ctx, speedStepRunCfg())
		if pass || !errors.Is(err, context.Canceled) {
			t.Fatalf("RunContext() = (%v, %v), want (false, context.Canceled)", pass, err)
		}
		if lt.Cfg.GetFailCount() != 1 {
			t.Errorf("FailCount = %d, want 1", lt.Cfg.GetFailCount())
		}

		var gotFailDiag, stepErr, runErr bool
		for _, a := range parseOCPArtifacts(t, ocpPath) {
			if a.TestStepArtifact.Diagnosis.Type == "FAIL" && a.TestStepArtifact.Diagnosis.Verdict == "ltt-failed" {
				gotFailDiag = true
			}
			stepErr = stepErr || a.TestStepArtifact.TestStepEnd.Status == "ERROR"
			runErr = runErr || a.TestRunArtifact.TestRunEnd.Status == "ERROR"
		}
		if !gotFailDiag || !stepErr || !runErr {
			t.Errorf("OCP cancel-after-fail: failDiag=%v stepErr=%v runErr=%v, want all true", gotFailDiag, stepErr, runErr)
		}
	})

	t.Run("non-canceled passing run reports COMPLETE/PASS", func(t *testing.T) {
		_, ocpPath := newOCPTestLink(t)
		lt := newSpeedStepLinktest(3, 5)
		lt.Cfg.Iterations = 1
		lt.Cfg.Parallel = proto.Bool(false)
		stubLinkTrainEnv(t, []*Linktest{lt})

		pass, err := RunContext(t.Context(), speedStepRunCfg())
		if !pass || err != nil || !lt.Pass {
			t.Errorf("RunContext() = (%v, %v), lt.Pass=%v, want (true, nil), true", pass, err, lt.Pass)
		}
		if testRunEnd.GetStatus() != ocppb.TestRunEnd_COMPLETE || testRunEnd.GetResult() != ocppb.TestRunEnd_PASS {
			t.Errorf("testRunEnd = %v, want COMPLETE/PASS", testRunEnd)
		}
		var runPass bool
		for _, a := range parseOCPArtifacts(t, ocpPath) {
			runPass = runPass || (a.TestRunArtifact.TestRunEnd.Status == "COMPLETE" && a.TestRunArtifact.TestRunEnd.Result == "PASS")
		}
		if !runPass {
			t.Errorf("OCP output missing TestRunEnd COMPLETE/PASS")
		}
	})

	t.Run("non-canceled training failure reports COMPLETE/FAIL", func(t *testing.T) {
		f, _ := newOCPTestLink(t)
		f.refuse = map[uint16]bool{3: true}

		lt := newSpeedStepLinktest(3, 5)
		lt.Cfg.Iterations = 2
		lt.Cfg.Continue = proto.Bool(false)
		lt.Cfg.Parallel = proto.Bool(false)
		stubLinkTrainEnv(t, []*Linktest{lt})

		pass, err := RunContext(t.Context(), speedStepRunCfg())
		if pass || err != nil || lt.Pass {
			t.Errorf("RunContext() = (%v, %v), lt.Pass=%v, want (false, nil), false", pass, err, lt.Pass)
		}
		if testRunEnd.GetStatus() != ocppb.TestRunEnd_COMPLETE || testRunEnd.GetResult() != ocppb.TestRunEnd_FAIL {
			t.Errorf("testRunEnd = %v, want COMPLETE/FAIL", testRunEnd)
		}
	})
}

func newCTOFakeLink(t *testing.T) (*fakeSpeedStepLink, string) {
	t.Helper()
	l, ocpPath := newOCPTestLink(t)
	l.dspFlags = 0x0042
	l.uspFlags = 0x0002
	l.dspDevCap2 = 0x000f
	l.uspDevCap2 = 0x0007
	l.dspDevCtl2 = 0x0020
	l.uspDevCtl2 = 0x1000
	return l, ocpPath
}

func newCTOLT(iters int32, parallel bool) *Linktest {
	lt := newSpeedStepLinktest(3, 5)
	lt.Cfg.Iterations = iters
	lt.Cfg.CompletionTimeout = pb.LinkTrain_CTO_MS260_TO_MS900
	lt.Cfg.Parallel = proto.Bool(parallel)
	return lt
}

func ctoSpeedStepCfg() *pb.LinkTrain {
	cfg := speedStepRunCfg()
	cfg.CompletionTimeout = pb.LinkTrain_CTO_MS260_TO_MS900
	return cfg
}

func TestCompletionTimeoutValidation(t *testing.T) {
	wantSpecs := map[pb.LinkTrain_CompletionTimeout]ctoSpec{
		pb.LinkTrain_CTO_US50_TO_US100:    {regVal: 0x1, capBit: 0x1},
		pb.LinkTrain_CTO_MS1_TO_MS10:      {regVal: 0x2, capBit: 0x1},
		pb.LinkTrain_CTO_MS16_TO_MS55:     {regVal: 0x5, capBit: 0x2},
		pb.LinkTrain_CTO_MS65_TO_MS210:    {regVal: 0x6, capBit: 0x2},
		pb.LinkTrain_CTO_MS260_TO_MS900:   {regVal: 0x9, capBit: 0x4},
		pb.LinkTrain_CTO_MS1000_TO_MS3500: {regVal: 0xa, capBit: 0x4},
		pb.LinkTrain_CTO_S4_TO_S13:        {regVal: 0xd, capBit: 0x8},
		pb.LinkTrain_CTO_S17_TO_S64:       {regVal: 0xe, capBit: 0x8},
	}
	for enum, want := range wantSpecs {
		for _, m := range []pb.LinkTrain_Method{
			pb.LinkTrain_M_RETRAIN_DEFAULT,
			pb.LinkTrain_M_RETRAIN_WITH_EQ,
			pb.LinkTrain_M_SPEED_STEP,
		} {
			got, has, err := validateCompletionTimeout(&pb.LinkTrain{Method: m, CompletionTimeout: enum})
			if err != nil || !has || got != want {
				t.Errorf("validateCompletionTimeout(%s, %s) = (%+v, %v, %v), want (%+v, true, nil)",
					m, enum, got, has, err, want)
			}
		}
	}
	if _, has, err := validateCompletionTimeout(&pb.LinkTrain{Method: pb.LinkTrain_M_SBR}); err != nil || has {
		t.Errorf("validateCompletionTimeout(UNSPECIFIED) = (_, %v, %v), want (false, nil)", has, err)
	}
	if _, _, err := validateCompletionTimeout(&pb.LinkTrain{
		Method:            pb.LinkTrain_M_SPEED_STEP,
		CompletionTimeout: 99,
	}); err == nil || !strings.Contains(err.Error(), "unsupported completion_timeout") {
		t.Errorf("unknown CTO enum: got %v", err)
	}
	for _, m := range []pb.LinkTrain_Method{pb.LinkTrain_M_SBR, pb.LinkTrain_M_REENABLE, pb.LinkTrain_Method(99)} {
		_, _, err := validateCompletionTimeout(&pb.LinkTrain{
			Method:            m,
			CompletionTimeout: pb.LinkTrain_CTO_MS260_TO_MS900,
		})
		if err == nil || !strings.Contains(err.Error(), "not supported with "+m.String()) {
			t.Errorf("method %s: got %v, want not supported error", m, err)
		}
	}
	var parsed pb.LinkTrain
	if err := prototext.Unmarshal([]byte("completion_timeout: CTO_MS260_TO_MS900"), &parsed); err != nil ||
		parsed.GetCompletionTimeout() != pb.LinkTrain_CTO_MS260_TO_MS900 {
		t.Errorf("prototext.Unmarshal() = (%v, %v)", parsed.GetCompletionTimeout(), err)
	}

	rangeC := ctoSpecs[pb.LinkTrain_CTO_MS260_TO_MS900]
	for _, tc := range []struct {
		name    string
		flags   uint16
		devCap2 uint32
		wantSub string
	}{
		{name: "valid ABCD", flags: 0x0002, devCap2: 0x000f},
		{name: "valid BCD", flags: 0x0002, devCap2: 0x000e},
		{name: "valid BC", flags: 0x0002, devCap2: 0x0006},
		{name: "unsupported AB", flags: 0x0002, devCap2: 0x0003, wantSub: "does not support requested"},
		{name: "non-programmable", flags: 0x0002, devCap2: 0x0000, wantSub: "does not support programmable"},
		{name: "reserved 0x4", flags: 0x0002, devCap2: 0x0004, wantSub: "reserved DevCap2[3:0]=0x4"},
		{name: "reserved 0x5", flags: 0x0002, devCap2: 0x0005, wantSub: "reserved DevCap2[3:0]=0x5"},
		{name: "reserved 0x8", flags: 0x0002, devCap2: 0x0008, wantSub: "reserved DevCap2[3:0]=0x8"},
		{name: "CapVer 1", flags: 0x0001, devCap2: 0x000f, wantSub: "version 1 < 2"},
		{name: "unreachable flags", flags: 0xffff, devCap2: 0x000f, wantSub: "0xffff"},
		{name: "unreachable DevCap2", flags: 0x0002, devCap2: 0xffffffff, wantSub: "0xffffffff"},
	} {
		(&fakeSpeedStepLink{dspFlags: tc.flags, dspDevCap2: tc.devCap2}).install(t)
		err := validatePortCTO(pci.Dev{}, fakeDspCap, "DSP", rangeC)
		if (tc.wantSub == "" && err != nil) || (tc.wantSub != "" && (err == nil || !strings.Contains(err.Error(), tc.wantSub))) {
			t.Errorf("%s: validatePortCTO() = %v, want %q", tc.name, err, tc.wantSub)
		}
	}

	origScan := pciScanDevices
	t.Cleanup(func() { pciScanDevices = origScan })
	pciScanDevices = func() pci.Dev {
		t.Error("pciScanDevices called")
		return pci.Dev{}
	}
	if _, err := LinkTrain(&pb.LinkTrain{
		LinkTarget:        &pb.PcieLinkTarget{AllLinks: proto.Bool(true)},
		Method:            pb.LinkTrain_M_SBR,
		CompletionTimeout: pb.LinkTrain_CTO_MS260_TO_MS900,
	}); err == nil || !strings.Contains(err.Error(), "M_SBR") {
		t.Errorf("LinkTrain(M_SBR) = %v, want M_SBR error", err)
	}

	t.Run("RunContext fails upfront on link 2 USP without mutating link 1", func(t *testing.T) {
		f, _ := newCTOFakeLink(t)
		origLong, uspReads := pciReadLong, 0
		pciReadLong = func(d pci.Dev, a int32) uint32 {
			if a == fakeUspCap+pci.ExpDevCap2 {
				uspReads++
				if uspReads == 2 {
					return 0x0003 // Link 2 USP supports Ranges A+B only; lacks Range C.
				}
			}
			return origLong(d, a)
		}
		stubLinkTrainEnv(t, []*Linktest{newCTOLT(1, true), newCTOLT(1, true)})
		if pass, err := RunContext(t.Context(), ctoSpeedStepCfg()); pass || err == nil ||
			!strings.Contains(err.Error(), "does not support requested") {
			t.Fatalf("RunContext() = (%v, %v), want DevCap2 range error", pass, err)
		}
		if len(f.devCtl2Writes) != 0 || f.retrains != 0 {
			t.Errorf("mutated link 1 (writes=%v retrains=%d), want none", f.devCtl2Writes, f.retrains)
		}
	})
}

func TestCompletionTimeoutBracket(t *testing.T) {
	t.Run("RMW preserves upper bits, restores LIFO, and skips noop/unspecified/zero-iter writes", func(t *testing.T) {
		f, _ := newCTOFakeLink(t)
		lt := newCTOLT(2, false)
		trainLoop(t.Context(), lt)
		wantWrites := []string{"DSP:0029", "USP:1009", "USP:1000", "DSP:0020"}
		if !lt.Pass || !slices.Equal(f.devCtl2Writes, wantWrites) {
			t.Errorf("Pass=%v writes=%v, want true/%v", lt.Pass, f.devCtl2Writes, wantWrites)
		}
		if len(f.retrainDevCtl2) != 4 || slices.ContainsFunc(f.retrainDevCtl2, func(v string) bool { return v != "0029/1009" }) {
			t.Errorf("DevCtl2 during retrain = %v, want 4x 0029/1009", f.retrainDevCtl2)
		}
		if orig, err := writeDevCtl2CTO(pci.Dev{}, fakeDspCap, "DSP", 0x0); err != nil || orig != 0x0 || len(f.devCtl2Writes) != 4 {
			t.Errorf("noop writeDevCtl2CTO() = (%#x, %v) writes=%v", orig, err, f.devCtl2Writes)
		}

		f2, _ := newCTOFakeLink(t)
		ltUnspecified := newSpeedStepLinktest(3, 5)
		ltUnspecified.Cfg.Iterations = 1
		trainLoop(t.Context(), ltUnspecified)
		if !ltUnspecified.Pass || len(f2.devCtl2Writes) != 0 {
			t.Errorf("CTO_UNSPECIFIED: Pass=%v writes=%v, want true/[]", ltUnspecified.Pass, f2.devCtl2Writes)
		}

		f3, _ := newCTOFakeLink(t)
		trainLoop(t.Context(), newCTOLT(0, false))
		if len(f3.devCtl2Writes) != 0 {
			t.Errorf("iterations=0 writes=%v, want none", f3.devCtl2Writes)
		}

		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		f4, _ := newCTOFakeLink(t)
		trainLoop(canceled, newCTOLT(2, false))
		if len(f4.devCtl2Writes) != 0 {
			t.Errorf("trainLoop(canceled) writes=%v, want none", f4.devCtl2Writes)
		}
	})

	t.Run("verify mismatch and unreachable readbacks roll back safely", func(t *testing.T) {
		f, _ := newCTOFakeLink(t)
		f.uspDevCtl2RO = true
		lt := newCTOLT(1, false)
		trainLoop(t.Context(), lt)
		wantRO := []string{"DSP:0029", "USP:1009", "DSP:0020"}
		if lt.Pass || lt.Cfg.GetFailCount() != 1 || f.retrains != 0 ||
			f.dspDevCtl2 != 0x0020 || !slices.Equal(f.devCtl2Writes, wantRO) {
			t.Errorf("USP RO: Pass=%v Fail=%d retrains=%d DSP=%#04x writes=%v",
				lt.Pass, lt.Cfg.GetFailCount(), f.retrains, f.dspDevCtl2, f.devCtl2Writes)
		}

		fUnreachUSP, _ := newCTOFakeLink(t)
		fUnreachUSP.uspDevCtl2 = 0xffff
		if _, err := newCTOLT(1, false).applyCTO(t.Context(), ctoSpecs[pb.LinkTrain_CTO_MS260_TO_MS900]); err == nil ||
			fUnreachUSP.dspDevCtl2 != 0x0020 || !slices.Equal(fUnreachUSP.devCtl2Writes, []string{"DSP:0029", "DSP:0020"}) {
			t.Errorf("USP orig=0xffff: err=%v DSP=%#04x writes=%v", err, fUnreachUSP.dspDevCtl2, fUnreachUSP.devCtl2Writes)
		}

		fClamp, _ := newCTOFakeLink(t)
		origWrite := pciWriteWord
		pciWriteWord = func(d pci.Dev, a int32, v uint16) {
			if a == fakeDspCap+pci.ExpDevCtl2 && v == 0x0029 {
				v = 0x0025 // Clamped readback neither target nor orig.
			}
			origWrite(d, a, v)
		}
		if _, err := writeDevCtl2CTO(pci.Dev{}, fakeDspCap, "DSP", 0x9); err == nil || fClamp.dspDevCtl2 != 0x0020 {
			t.Errorf("DSP clamp: err=%v DSP=%#04x, want err and rollback to 0x0020", err, fClamp.dspDevCtl2)
		}

		fPostFF, _ := newCTOFakeLink(t)
		origWriteFF := pciWriteWord
		pciWriteWord = func(d pci.Dev, a int32, v uint16) {
			origWriteFF(d, a, v)
			if a == fakeDspCap+pci.ExpDevCtl2 {
				fPostFF.dspDevCtl2 = 0xffff // Device dropped right after write.
			}
		}
		if _, err := writeDevCtl2CTO(pci.Dev{}, fakeDspCap, "DSP", 0x9); err == nil ||
			!slices.Equal(fPostFF.devCtl2Writes, []string{"DSP:0029"}) {
			t.Errorf("post-write 0xffff: err=%v writes=%v, want err and no rollback write", err, fPostFF.devCtl2Writes)
		}
	})

	t.Run("restorePortCTO readback mismatch does not roll back to widened CTO", func(t *testing.T) {
		f, _ := newCTOFakeLink(t)
		f.dspDevCtl2 = 0x0029
		f.dspDevCtl2RO = true
		newCTOLT(1, false).restorePortCTO(t.Context(), pci.Dev{}, fakeDspCap, "DSP", 0x0)
		if !slices.Equal(f.devCtl2Writes, []string{"DSP:0020"}) {
			t.Errorf("RO restore writes=%v, want single [DSP:0020] with no rollback", f.devCtl2Writes)
		}
	})

	t.Run("restores LIFO on cancel, link-down, LT=1 poll, timeout, 0xffff LnkSta, and panic", func(t *testing.T) {
		fCancel, _ := newCTOFakeLink(t)
		ctxCancel, cancelRun := context.WithCancel(t.Context())
		defer cancelRun()
		origWriteC := pciWriteWord
		pciWriteWord = func(d pci.Dev, a int32, v uint16) {
			origWriteC(d, a, v)
			if a == fakeDspCap+pci.ExpLnkCtl && fCancel.retrains == 2 {
				cancelRun()
			}
		}
		ltCancel := newCTOLT(3, false)
		trainLoop(ctxCancel, ltCancel)
		if ltCancel.Cfg.GetPassCount() != 1 || !slices.Equal(fCancel.devCtl2Writes, []string{"DSP:0029", "USP:1009", "USP:1000", "DSP:0020"}) {
			t.Errorf("mid-run cancel: PassCount=%d writes=%v", ltCancel.Cfg.GetPassCount(), fCancel.devCtl2Writes)
		}

		fDrop, _ := newCTOFakeLink(t)
		fDrop.dropOnRetrain = true
		trainLoop(t.Context(), newCTOLT(1, false))
		if !slices.Equal(fDrop.devCtl2Writes, []string{"DSP:0029", "USP:1009", "DSP:0020"}) {
			t.Errorf("DL_Active=0 writes=%v, want [DSP:0029 USP:1009 DSP:0020]", fDrop.devCtl2Writes)
		}

		fPoll, _ := newCTOFakeLink(t)
		fPoll.dspDevCtl2 = 0x0029
		fPoll.uspDevCtl2 = 0x1009
		fPoll.queue = []uint16{pci.ExpLnkStaDLActive | pci.ExpLnkStaTrain | 5, pci.ExpLnkStaDLActive | 5}
		newCTOLT(1, false).restoreCTO(t.Context(), 0x0, 0x0)
		if !slices.Equal(fPoll.devCtl2Writes, []string{"USP:1000", "DSP:0020"}) ||
			!slices.Equal(fPoll.pollDSPDevCtl2, []uint16{0x0029}) {
			t.Errorf("LT=1 poll: writes=%v pollDSP=%#04x", fPoll.devCtl2Writes, fPoll.pollDSPDevCtl2)
		}

		fPoll.queue = []uint16{pci.ExpLnkStaDLActive | 5, 0}
		newCTOLT(1, false).restoreCTO(t.Context(), 0x0, 0x0)
		lt0Left := len(fPoll.queue)
		fPoll.dspDevCtl2 = 0xffff
		fPoll.uspDevCtl2 = 0x1009
		fPoll.queue = []uint16{0xffff, pci.ExpLnkStaDLActive | 5}
		newCTOLT(1, false).restoreCTO(t.Context(), 0x0, 0x0)
		if lt0Left != 1 || fPoll.uspDevCtl2 != 0x1009 || len(fPoll.queue) != 1 || len(fPoll.devCtl2Writes) != 2 {
			t.Errorf("no-poll/0xffff: lt0Left=%d USP=%#04x queue=%#04x writes=%v",
				lt0Left, fPoll.uspDevCtl2, fPoll.queue, fPoll.devCtl2Writes)
		}

		fTimeout, _ := newCTOFakeLink(t)
		fTimeout.dspDevCtl2 = 0x0029
		fTimeout.uspDevCtl2 = 0x1009
		origRead := pciReadWord
		pciReadWord = func(d pci.Dev, a int32) uint16 {
			if a == fakeDspCap+pci.ExpLnkSta {
				return pci.ExpLnkStaDLActive | pci.ExpLnkStaTrain | 5
			}
			return origRead(d, a)
		}
		ltTimeout := newCTOLT(1, false)
		ltTimeout.linkStatusPollInterval = time.Millisecond
		ltTimeout.linkUpTimeout = 5 * time.Millisecond
		ltTimeout.restoreCTO(t.Context(), 0x0, 0x0)
		if !slices.Equal(fTimeout.devCtl2Writes, []string{"DSP:0020"}) || fTimeout.uspDevCtl2 != 0x1009 {
			t.Errorf("pollNotTraining timeout: writes=%v USP=%#04x, want [DSP:0020]/0x1009",
				fTimeout.devCtl2Writes, fTimeout.uspDevCtl2)
		}

		fPanic, _ := newCTOFakeLink(t)
		origWriteP := pciWriteWord
		pciWriteWord = func(d pci.Dev, a int32, v uint16) {
			if a == fakeDspCap+pci.ExpLnkCtl {
				panic("simulated training panic")
			}
			origWriteP(d, a, v)
		}
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			trainLoop(t.Context(), newCTOLT(1, false))
		}()
		if recovered == nil || fPanic.dspDevCtl2 != 0x0020 || fPanic.uspDevCtl2 != 0x1000 {
			t.Errorf("panic unwind: recovered=%v DSP=%#04x USP=%#04x, want panic and restored DevCtl2",
				recovered, fPanic.dspDevCtl2, fPanic.uspDevCtl2)
		}
	})

	t.Run("nests inside recover_pcie_cap_ctrl_regs without capturing override", func(t *testing.T) {
		f, _ := newCTOFakeLink(t)
		lt := newCTOLT(1, false)
		lt.Cfg.RecoverPcieCapCtrlRegs = true
		if err := extendLinkTrainFields(lt.Usp, lt.Cfg, lt.uspPCIeCapOffset); err != nil {
			t.Fatalf("extendLinkTrainFields(): %v", err)
		}
		lt.recs = filterFields(lt.Cfg.GetField(), pb.LinkTrain_PciConfigField_S_RECOVER)
		trainLoop(t.Context(), lt)
		wantWrites := []string{"DSP:0029", "USP:1009", "USP:1000", "DSP:0020", "USP:1000"}
		if !lt.Pass || !slices.Equal(f.devCtl2Writes, wantWrites) {
			t.Errorf("Pass=%v writes=%v, want true/%v", lt.Pass, f.devCtl2Writes, wantWrites)
		}
		if !slices.ContainsFunc(lt.recs, func(r *pb.LinkTrain_PciConfigField) bool {
			return r.GetName() == "PcieDeviceControl2" && r.GetVal() == 0x1000
		}) {
			t.Errorf("lt.recs missing original PcieDeviceControl2=0x1000: %v", lt.recs)
		}
	})
}

func newShortTimeoutLT() *Linktest {
	lt := newSpeedStepLinktest(1, 5)
	lt.linkUpTimeout = 8 * time.Millisecond
	return lt
}

func TestWaitDspL0(t *testing.T) {
	const (
		gen5L0 = pci.ExpLnkStaDLActive | 5
		gen5LT = pci.ExpLnkStaDLActive | pci.ExpLnkStaTrain | 5
	)
	tests := []struct {
		name     string
		queue    []uint16
		constDsp uint16
		down     bool
		wantSta  uint16
		wantCode TrainErrorCode
	}{
		{name: "already in L0", wantSta: gen5L0, wantCode: ErrNone},
		{name: "transient LT clears to L0", queue: []uint16{gen5LT, gen5L0}, wantSta: gen5L0, wantCode: ErrNone},
		{name: "stuck in LT with DL_Active", constDsp: gen5LT, wantSta: gen5LT, wantCode: ErrLinkUpTimeout},
		{name: "stuck in LT without DL_Active", constDsp: pci.ExpLnkStaTrain, wantSta: pci.ExpLnkStaTrain, wantCode: ErrLinkDown},
		{name: "DL_Active cleared", down: true, wantSta: 0, wantCode: ErrLinkDown},
		{name: "DSP 0xffff immediately", queue: []uint16{0xffff}, wantSta: 0xffff, wantCode: ErrLinkDown},
		{name: "DSP 0xffff during LT poll", queue: []uint16{gen5LT, 0xffff}, wantSta: 0xffff, wantCode: ErrLinkDown},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newGen5FakeLink(t)
			f.queue = tc.queue
			f.constDsp = tc.constDsp
			f.down = tc.down

			gotSta, err := newShortTimeoutLT().waitDspL0()
			if gotSta != tc.wantSta {
				t.Errorf("waitDspL0() status = 0x%04x, want 0x%04x", gotSta, tc.wantSta)
			}
			if tc.wantCode == ErrNone {
				if err != nil {
					t.Errorf("waitDspL0() unexpected error: %v", err)
				}
				return
			}
			if !errors.Is(err, &TrainError{Code: tc.wantCode}) {
				t.Errorf("waitDspL0() err = %v, want TrainError{%v}", err, tc.wantCode)
			}
			if f.uspReads != 0 {
				t.Errorf("waitDspL0() USP reads = %d, want 0", f.uspReads)
			}
		})
	}
}

func TestPollingTimeoutDspL0Gating(t *testing.T) {
	pollOps := []struct {
		name string
		run  func(*Linktest) error
	}{
		{name: "pollLinkSpeed", run: func(lt *Linktest) error { return lt.pollLinkSpeed(3, false, 8*time.Millisecond) }},
		{name: "pollRetrainComplete", run: func(lt *Linktest) error { return lt.pollRetrainComplete(5) }},
		{name: "pollLinkUp", run: func(lt *Linktest) error { return lt.pollLinkUp(5) }},
	}
	tests := []struct {
		name         string
		constDsp     uint16
		uspAllOnes   bool
		wantCode     TrainErrorCode
		wantUspReads int
	}{
		{name: "DSP unreachable 0xffff", constDsp: 0xffff, wantCode: ErrLinkDown, wantUspReads: 0},
		{name: "DSP DL_Active=0", constDsp: 0, wantCode: ErrLinkDown, wantUspReads: 0},
		{name: "DSP LT=1 with DL_Active=0", constDsp: pci.ExpLnkStaTrain, wantCode: ErrLinkDown, wantUspReads: 0},
		{name: "DSP stuck in LT with DL_Active=1", constDsp: pci.ExpLnkStaDLActive | pci.ExpLnkStaTrain | 1, wantCode: ErrLinkUpTimeout, wantUspReads: 0},
		{name: "DSP L0 wrong speed and USP 0xffff", constDsp: pci.ExpLnkStaDLActive | 1, uspAllOnes: true, wantCode: ErrLinkDown, wantUspReads: 1},
		{name: "DSP L0 wrong speed and USP reachable", constDsp: pci.ExpLnkStaDLActive | 1, wantCode: ErrLinkUpTimeout, wantUspReads: 1},
	}
	for _, op := range pollOps {
		for _, tc := range tests {
			t.Run(op.name+"/"+tc.name, func(t *testing.T) {
				f := newGen5FakeLink(t)
				f.constDsp = tc.constDsp
				f.down = tc.constDsp == 0
				f.uspAllOnes = tc.uspAllOnes

				err := op.run(newShortTimeoutLT())
				if !errors.Is(err, &TrainError{Code: tc.wantCode}) {
					t.Errorf("%s() err = %v, want TrainError{%v}", op.name, err, tc.wantCode)
				}
				if tc.wantUspReads == 0 {
					if f.uspReads != 0 {
						t.Errorf("%s() uspReads=%d, want 0", op.name, f.uspReads)
					}
				} else if op.name == "pollLinkUp" {
					if f.uspReads < 1 {
						t.Errorf("%s() uspReads=%d, want >= 1", op.name, f.uspReads)
					}
				} else if f.uspReads != tc.wantUspReads {
					t.Errorf("%s() uspReads=%d, want %d", op.name, f.uspReads, tc.wantUspReads)
				}
				if f.uspMidRetrain != 0 {
					t.Errorf("%s() uspMidRetrain=%d, want 0", op.name, f.uspMidRetrain)
				}
			})
		}
	}

	t.Run("pollRetrainComplete defers USP read until L0 with BWMGMT=1", func(t *testing.T) {
		const gen5L0 = pci.ExpLnkStaDLActive | 5
		f := newGen5FakeLink(t)
		f.queue = []uint16{gen5L0, gen5L0 | pci.ExpLnkStaTrain, gen5L0 | pci.ExpLnkStaBWMgmt}
		if err := newShortTimeoutLT().pollRetrainComplete(5); err != nil {
			t.Fatalf("pollRetrainComplete() unexpected error: %v", err)
		}
		if f.uspReads != 1 || f.uspMidRetrain != 0 {
			t.Errorf("pollRetrainComplete() uspReads=%d uspMidRetrain=%d, want 1/0", f.uspReads, f.uspMidRetrain)
		}
	})
}

func TestTrainingHelpersDspL0Gating(t *testing.T) {
	t.Run("restoreTargetSpeed waits for transient LT before reading USP", func(t *testing.T) {
		f := newGen5FakeLink(t)
		f.speed = 1
		f.queue = []uint16{pci.ExpLnkStaDLActive | pci.ExpLnkStaTrain | 1, pci.ExpLnkStaDLActive | 1}

		err := newShortTimeoutLT().restoreTargetSpeed(0x0025, 5, eqControl{}, false)
		if err != nil || f.uspMidRetrain != 0 || f.speed != 5 || f.retrains != 1 {
			t.Errorf("restoreTargetSpeed() err=%v uspMidRetrain=%d speed=%d retrains=%d, want nil/0/5/1",
				err, f.uspMidRetrain, f.speed, f.retrains)
		}
	})

	t.Run("supportedLinkSpeeds rejects 0xffffffff as ErrLinkDown", func(t *testing.T) {
		f := newGen5FakeLink(t)
		f.dspLnkCap2 = 0xffffffff
		if _, err := supportedLinkSpeeds(pci.Dev{}, fakeDspCap); !isLinkDown(err) {
			t.Errorf("supportedLinkSpeeds(0xffffffff) err = %v, want ErrLinkDown", err)
		}
	})

	t.Run("secondaryBusReset post-SBR classification gates USP on DSP L0", func(t *testing.T) {
		origTeardown := Teardownwait
		Teardownwait = 0
		t.Cleanup(func() { Teardownwait = origTeardown })
		const gen5L0 = pci.ExpLnkStaDLActive | 5
		cases := []struct {
			name            string
			postDsp         uint16
			postUsp         uint16
			wantCode        TrainErrorCode
			wantPostUspRead int
		}{
			{name: "DSP 0xffff", postDsp: 0xffff, postUsp: 0xffff, wantCode: ErrLinkDown, wantPostUspRead: 0},
			{name: "DSP DL_Active=0", postDsp: 0, postUsp: 0xffff, wantCode: ErrLinkDown, wantPostUspRead: 0},
			{name: "DSP DL_Active=1 LT=1", postDsp: gen5L0 | pci.ExpLnkStaTrain, postUsp: gen5L0, wantCode: ErrLinkUpTimeout, wantPostUspRead: 0},
			{name: "DSP L0 USP 0xffff", postDsp: gen5L0, postUsp: lnkdownUspLnkSta, wantCode: ErrLinkDown, wantPostUspRead: 1},
			{name: "DSP L0 speed downgrade", postDsp: pci.ExpLnkStaDLActive | 1, postUsp: pci.ExpLnkStaDLActive | 1, wantCode: ErrLinkUpTimeout, wantPostUspRead: 1},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				origRead, origWrite := pciReadWord, pciWriteWord
				t.Cleanup(func() { pciReadWord, pciWriteWord = origRead, origWrite })
				var bridgeCtl uint16
				var sbrCleared bool
				var postUspReads int
				pciReadWord = func(_ pci.Dev, addr int32) uint16 {
					switch addr {
					case pci.RegBridgeCtl:
						return bridgeCtl
					case fakeDspCap + pci.ExpLnkSta:
						if sbrCleared {
							return tc.postDsp
						}
						return gen5L0
					case fakeUspCap + pci.ExpLnkSta:
						if sbrCleared {
							postUspReads++
							return tc.postUsp
						}
						return gen5L0
					default:
						return 0
					}
				}
				pciWriteWord = func(_ pci.Dev, addr int32, val uint16) {
					if addr == pci.RegBridgeCtl {
						bridgeCtl = val
						if val&pci.BridgeCtlBusReset == 0 {
							sbrCleared = true
						}
					}
				}
				err := newShortTimeoutLT().secondaryBusReset()
				if !errors.Is(err, &TrainError{Code: tc.wantCode}) {
					t.Errorf("secondaryBusReset() err = %v, want TrainError{%v}", err, tc.wantCode)
				}
				if postUspReads != tc.wantPostUspRead {
					t.Errorf("secondaryBusReset() post-SBR USP reads = %d, want %d", postUspReads, tc.wantPostUspRead)
				}
			})
		}
	})

	helperOps := []struct {
		name string
		run  func(*Linktest) error
	}{
		{name: "restoreTargetSpeed", run: func(lt *Linktest) error { return lt.restoreTargetSpeed(0x0025, 5, eqControl{}, false) }},
		{name: "speedStep", run: func(lt *Linktest) error { return lt.speedStep() }},
		{name: "uspLinkSpeed", run: func(lt *Linktest) error { _, err := lt.uspLinkSpeed(); return err }},
		{name: "retrainLink", run: func(lt *Linktest) error { return lt.retrainLink(false) }},
		{name: "retrainToSpeed", run: func(lt *Linktest) error { return lt.retrainToSpeed(3, eqControl{}) }},
	}
	dspCases := []struct {
		name     string
		constDsp uint16
		wantCode TrainErrorCode
	}{
		{name: "DSP stuck in LT", constDsp: pci.ExpLnkStaDLActive | pci.ExpLnkStaTrain | 1, wantCode: ErrLinkUpTimeout},
		{name: "DSP DL_Active=0", constDsp: 0, wantCode: ErrLinkDown},
		{name: "DSP LT=1 without DL_Active", constDsp: pci.ExpLnkStaTrain, wantCode: ErrLinkDown},
		{name: "DSP 0xffff", constDsp: 0xffff, wantCode: ErrLinkDown},
	}
	for _, op := range helperOps {
		for _, tc := range dspCases {
			t.Run(op.name+"/"+tc.name, func(t *testing.T) {
				f := newGen5FakeLink(t)
				f.speed = 1
				f.constDsp = tc.constDsp
				f.down = tc.constDsp == 0

				err := op.run(newShortTimeoutLT())
				if !errors.Is(err, &TrainError{Code: tc.wantCode}) {
					t.Errorf("%s() err = %v, want TrainError{%v}", op.name, err, tc.wantCode)
				}
				if f.uspReads != 0 || f.uspMidRetrain != 0 || f.retrains != 0 {
					t.Errorf("%s() uspReads=%d uspMidRetrain=%d retrains=%d, want 0/0/0",
						op.name, f.uspReads, f.uspMidRetrain, f.retrains)
				}
			})
		}
	}
}

func stubDspL0Word(usp uint16) {
	pciReadWord = func(_ pci.Dev, addr int32) uint16 {
		if addr == 0x40+pci.ExpLnkSta {
			return pci.ExpLnkStaDLActive | 5
		}
		return usp
	}
}

func newSpeedCheckField(state pb.LinkTrain_PciConfigField_StateEnum) *pb.LinkTrain_PciConfigField {
	return &pb.LinkTrain_PciConfigField{
		Name: "Speed", State: state, Addr: uint32(fakeUspCap + pci.ExpLnkSta),
		Size: pb.LinkTrain_PciConfigField_UINT16, Mask: pci.ExpLnkStaSpeedMask, Expected: proto.Uint32(5),
	}
}

func newConfigField(addr uint32, sz pb.LinkTrain_PciConfigField_SizeEnum, mask uint32, st pb.LinkTrain_PciConfigField_StateEnum) *pb.LinkTrain_PciConfigField {
	return &pb.LinkTrain_PciConfigField{Name: "F", Addr: addr, Size: sz, Mask: mask, State: st}
}

func TestCheckGatingOnDspL0(t *testing.T) {
	sChk, sPass := pb.LinkTrain_PciConfigField_S_CHECK, pb.LinkTrain_PciConfigField_S_PASS
	for _, tc := range []struct {
		name           string
		initSt, wantSt pb.LinkTrain_PciConfigField_StateEnum
		queue          []uint16
		constDsp       uint16
		down           bool
		wantRes        checkResult
		wantReads      int
	}{
		{"waits for transient LT", sChk, sPass, []uint16{pci.ExpLnkStaDLActive | pci.ExpLnkStaTrain | 5, pci.ExpLnkStaDLActive | 5}, 0, false, checkPass, 1},
		{"clears stale S_PASS when DSP down", sPass, sChk, nil, 0, true, checkUnreachable, 0},
		{"clears stale S_PASS when DSP stuck LT", sPass, sChk, nil, pci.ExpLnkStaDLActive | pci.ExpLnkStaTrain | 5, false, checkNotL0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newCTOFakeLink(t)
			f.queue, f.constDsp, f.down = tc.queue, tc.constDsp, tc.down
			lt := newShortTimeoutLT()
			lt.chks = []*pb.LinkTrain_PciConfigField{newSpeedCheckField(tc.initSt)}
			lt.seriesID, lt.seriesCnt = []string{"speed"}, []int32{0}
			if got := lt.check(t.Context(), 0); got != tc.wantRes || lt.chks[0].GetState() != tc.wantSt || f.uspReads != tc.wantReads || f.uspMidRetrain != 0 {
				t.Errorf("check()=(%v,%v) uspReads=%d mid=%d, want (%v,%v)/%d/0", got, lt.chks[0].GetState(), f.uspReads, f.uspMidRetrain, tc.wantRes, tc.wantSt, tc.wantReads)
			}
		})
	}
}

func TestRecordRestoreAndLogGating(t *testing.T) {
	u8, u16, u32 := pb.LinkTrain_PciConfigField_UINT8, pb.LinkTrain_PciConfigField_UINT16, pb.LinkTrain_PciConfigField_UINT32
	sRec, sLog, sLogged := pb.LinkTrain_PciConfigField_S_RECOVER, pb.LinkTrain_PciConfigField_S_LOG, pb.LinkTrain_PciConfigField_S_LOGGED
	uspSta, uspCtl2, uspCap2 := uint32(fakeUspCap+pci.ExpLnkSta), uint32(fakeUspCap+pci.ExpDevCtl2), uint32(fakeUspCap+pci.ExpDevCap2)

	t.Run("all-ones unreachable vs live USP", func(t *testing.T) {
		f, _ := newCTOFakeLink(t)
		origRB, origWB := pciReadByte, pciWriteByte
		t.Cleanup(func() { pciReadByte, pciWriteByte = origRB, origWB })
		bReg, bWrites := uint8(0xff), 0
		pciReadByte = func(pci.Dev, int32) uint8 { return bReg }
		pciWriteByte = func(_ pci.Dev, _ int32, v uint8) { bReg = v; bWrites++ }

		// Live USP (VendorID=0x1ae0): legitimate UINT8 0xff passes record -> restore -> log -> check.
		lt := newShortTimeoutLT()
		lt.recs = []*pb.LinkTrain_PciConfigField{newConfigField(0x3c, u8, 0xff, sRec)}
		lt.logs = []*pb.LinkTrain_PciConfigField{newConfigField(0x3c, u8, 0xff, sLog)}
		if err := lt.record(); err != nil || lt.recs[0].GetVal() != 0xff {
			t.Fatalf("live record()=(%v,%#x), want (nil,0xff)", err, lt.recs[0].GetVal())
		}
		lt.restore(t.Context())
		lt.log()
		if bWrites != 1 || bReg != 0xff || lt.logs[0].GetState() != sLogged || lt.logs[0].GetVal() != 0xff {
			t.Errorf("live 0xff: writes=%d reg=%#x log=(%v,%#x)", bWrites, bReg, lt.logs[0].GetState(), lt.logs[0].GetVal())
		}
		chk := &pb.LinkTrain_PciConfigField{Name: "F", Addr: 0x3c, Size: u8, Mask: 0xff, State: pb.LinkTrain_PciConfigField_S_CHECK, Expected: proto.Uint32(0xff)}
		lt.chks, lt.seriesID, lt.seriesCnt = []*pb.LinkTrain_PciConfigField{chk}, []string{"int"}, []int32{0}
		if got := lt.check(t.Context(), 0); got != checkPass || chk.GetState() != pb.LinkTrain_PciConfigField_S_PASS || lt.seriesCnt[0] != 1 {
			t.Errorf("live 0xff check()=(%v,%v,%d), want (pass,S_PASS,1)", got, chk.GetState(), lt.seriesCnt[0])
		}

		// Unreachable USP (VendorID=0xffff): check clears stale S_PASS; record clears cached Vals across widths; log skips.
		f.uspAllOnes, f.uspDevCap2, f.uspDevCtl2 = true, 0xffffffff, 0x1000
		if got := lt.check(t.Context(), 1); got != checkUnreachable || chk.GetState() != pb.LinkTrain_PciConfigField_S_CHECK || lt.seriesCnt[0] != 1 {
			t.Errorf("dead 0xff check()=(%v,%v,%d), want (unreachable,S_CHECK,1)", got, chk.GetState(), lt.seriesCnt[0])
		}
		for _, tc := range []struct {
			name       string
			addr, mask uint32
			size       pb.LinkTrain_PciConfigField_SizeEnum
		}{{"UINT8", 0x20, 0xff, u8}, {"UINT16", uspSta, 0xffff, u16}, {"UINT32", uspCap2, 0xffffffff, u32}} {
			lt := newShortTimeoutLT()
			lt.recs = []*pb.LinkTrain_PciConfigField{newConfigField(uspCtl2, u16, 0xffff, sRec), newConfigField(tc.addr, tc.size, tc.mask, sRec)}
			if err := lt.record(); !isLinkDown(err) || lt.recs[0].Val != nil || lt.recs[1].Val != nil {
				t.Fatalf("%s record()=%v Vals=(%v,%v), want ErrLinkDown/nil", tc.name, err, lt.recs[0].Val, lt.recs[1].Val)
			}
			dspBefore := f.dspReads
			lt.restore(t.Context())
			if f.dspReads != dspBefore {
				t.Errorf("%s restore(nil Vals) dspReads=%d, want 0", tc.name, f.dspReads-dspBefore)
			}
		}
		lt.logs = []*pb.LinkTrain_PciConfigField{newConfigField(uspSta, u16, 0xffff, sLog), newConfigField(uspCtl2, u16, 0xffff, sLog)}
		lt.log()
		if lt.logs[0].GetState() != sLog || lt.logs[1].GetState() != sLog {
			t.Errorf("log(0xffff) states=(%v,%v), want S_LOG", lt.logs[0].GetState(), lt.logs[1].GetState())
		}
	})

	t.Run("record and log gate on DSP L0", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			down     bool
			constDsp uint16
			queue    []uint16
			wantCode TrainErrorCode
		}{
			{"down", true, 0, nil, ErrLinkDown},
			{"stuckLT", false, pci.ExpLnkStaDLActive | pci.ExpLnkStaTrain | 5, nil, ErrLinkUpTimeout},
			{"transientLT", false, 0, []uint16{pci.ExpLnkStaDLActive | pci.ExpLnkStaTrain | 5, pci.ExpLnkStaDLActive | 5}, ErrNone},
		} {
			f := newGen5FakeLink(t)
			f.down, f.constDsp, f.queue, f.uspDevCtl2 = tc.down, tc.constDsp, tc.queue, 0x1000
			lt := newShortTimeoutLT()
			lt.recs = []*pb.LinkTrain_PciConfigField{newConfigField(uspCtl2, u16, 0xffff, sRec)}
			lt.logs = []*pb.LinkTrain_PciConfigField{newConfigField(uspCtl2, u16, 0xffff, sLog)}
			err := lt.record()
			lt.log()
			if tc.wantCode == ErrNone {
				if err != nil || lt.recs[0].GetVal() != 0x1000 || lt.logs[0].GetState() != sLogged || f.uspMidRetrain != 0 {
					t.Errorf("%s: err=%v rec=%#x log=%v mid=%d", tc.name, err, lt.recs[0].GetVal(), lt.logs[0].GetState(), f.uspMidRetrain)
				}
			} else if !errors.Is(err, &TrainError{Code: tc.wantCode}) || lt.logs[0].GetState() != sLog || f.uspReads != 0 || f.uspMidRetrain != 0 {
				t.Errorf("%s: err=%v log=%v uspReads=%d mid=%d", tc.name, err, lt.logs[0].GetState(), f.uspReads, f.uspMidRetrain)
			}
		}
	})

	t.Run("restore RMW masks, mid-list abort, and L0 gating", func(t *testing.T) {
		f := newGen5FakeLink(t)
		origRB, origWB, origWL := pciReadByte, pciWriteByte, pciWriteLong
		t.Cleanup(func() { pciReadByte, pciWriteByte, pciWriteLong = origRB, origWB, origWL })
		bVal, lVal, writes := uint8(0xa5), uint32(0x12345678), 0
		f.uspDevCtl2, f.uspDevCap2 = 0x1234, lVal
		pciReadByte = func(pci.Dev, int32) uint8 { return bVal }
		pciWriteByte = func(_ pci.Dev, _ int32, v uint8) { bVal = v; writes++ }
		origWW := pciWriteWord
		pciWriteWord = func(d pci.Dev, a int32, v uint16) { origWW(d, a, v); writes++ }
		pciWriteLong = func(_ pci.Dev, _ int32, v uint32) { lVal = v; writes++ }

		rec := func(addr uint32, sz pb.LinkTrain_PciConfigField_SizeEnum, mask, val uint32) *pb.LinkTrain_PciConfigField {
			r := newConfigField(addr, sz, mask, sRec)
			r.Val = proto.Uint32(val)
			return r
		}
		lt := newShortTimeoutLT()
		lt.recs = []*pb.LinkTrain_PciConfigField{rec(0x20, u8, 0x0f, 0x03), rec(uspCtl2, u16, 0x00ff, 0x0056), rec(uspCap2, u32, 0x00ff0000, 0x00ab0000)}
		lt.restore(t.Context())
		if writes != 3 || bVal != 0xa3 || f.uspDevCtl2 != 0x1256 || lVal != 0x12ab5678 {
			t.Fatalf("RMW restore writes=%d vals=(%#x,%#x,%#x)", writes, bVal, f.uspDevCtl2, lVal)
		}

		// Link-down, unreachable all-ones mid-list abort (field 1 untouched), and stuck-LT (with live uspDevCtl2).
		writes = 0
		lt.recs = []*pb.LinkTrain_PciConfigField{rec(uspCtl2, u16, 0xffff, 0x1000), rec(uspCap2, u32, 0xffffffff, 0x55667788)}
		f.down = true
		if got := lt.check(t.Context(), 0); got != checkPass {
			t.Errorf("empty chks check()=%v, want pass", got)
		}
		lt.restore(t.Context())
		f.down, f.uspAllOnes, f.uspDevCtl2, lVal = false, true, 0xffff, 0x11223344
		lt.restore(t.Context())
		uspBeforeLT := f.uspReads
		f.uspAllOnes, f.uspDevCtl2, f.constDsp = false, 0x1000, pci.ExpLnkStaDLActive|pci.ExpLnkStaTrain|5
		lt.restore(t.Context())
		if writes != 0 || lVal != 0x11223344 || f.uspMidRetrain != 0 || f.uspReads != uspBeforeLT {
			t.Errorf("restore guards: writes=%d lVal=%#x mid=%d uspDelta=%d", writes, lVal, f.uspMidRetrain, f.uspReads-uspBeforeLT)
		}
	})
}

func TestSilentFalsePassHardening(t *testing.T) {
	cfg := &pb.LinkTrain{LinkTarget: &pb.PcieLinkTarget{AllLinks: proto.Bool(true)}}
	sChk, sErr := pb.LinkTrain_PciConfigField_S_CHECK, pb.LinkTrain_PciConfigField_S_ERROR
	tests := []struct {
		name, wantVerdict string
		iters, wantTotal  int32
		wantState         pb.LinkTrain_PciConfigField_StateEnum
		setup             func(*fakeSpeedStepLink, *Linktest)
	}{
		{"dropOnRetrain", deviceUnresponsiveVerdict, 1, 1, sChk, func(f *fakeSpeedStepLink, _ *Linktest) { f.dropOnRetrain = true }},
		{"dropOnLaterIteration", deviceUnresponsiveVerdict, 2, 2, sChk, func(f *fakeSpeedStepLink, _ *Linktest) {
			origWW := pciWriteWord
			pciWriteWord = func(d pci.Dev, addr int32, val uint16) {
				if addr == fakeDspCap+pci.ExpLnkCtl && val&pci.ExpLnkCtlRetrain != 0 && f.retrains >= 2 {
					f.dropOnRetrain = true
				}
				origWW(d, addr, val)
			}
		}},
		{"stuckLTOnLaterIteration", "ltt-failed", 2, 2, sChk, func(f *fakeSpeedStepLink, lt *Linktest) {
			lt.logs = []*pb.LinkTrain_PciConfigField{newConfigField(uint32(fakeUspCap+pci.ExpDevCtl2), pb.LinkTrain_PciConfigField_UINT16, 0xffff, pb.LinkTrain_PciConfigField_S_LOG)}
			origRW := pciReadWord
			pciReadWord = func(d pci.Dev, addr int32) uint16 {
				if addr == fakeDspCap+pci.ExpLnkSta && f.retrains >= 3 {
					f.lastDspSta = pci.ExpLnkStaDLActive | pci.ExpLnkStaTrain | 1
					return f.lastDspSta
				}
				return origRW(d, addr)
			}
		}},
		{"recordFail", deviceUnresponsiveVerdict, 1, 0, sChk, func(f *fakeSpeedStepLink, lt *Linktest) {
			f.uspAllOnes, f.uspDevCtl2, lt.Cfg.CompletionTimeout = true, 0xffff, pb.LinkTrain_CTO_MS260_TO_MS900
			lt.recs = []*pb.LinkTrain_PciConfigField{newConfigField(uint32(fakeUspCap+pci.ExpDevCtl2), pb.LinkTrain_PciConfigField_UINT16, 0xffff, pb.LinkTrain_PciConfigField_S_RECOVER)}
		}},
		{"initialCheckFail", "ltt-initial-checking-failed", 1, 1, sErr, func(f *fakeSpeedStepLink, _ *Linktest) { f.speed = 4 }},
		{"zeroIterations", "ltt-failed", 0, 1, sChk, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, ocpPath := newCTOFakeLink(t)
			lt := newShortTimeoutLT()
			lt.Cfg.Iterations, lt.Cfg.Continue = tc.iters, proto.Bool(false)
			lt.chks = []*pb.LinkTrain_PciConfigField{newSpeedCheckField(sChk)}
			if tc.setup != nil {
				tc.setup(f, lt)
			}
			stubLinkTrainEnv(t, []*Linktest{lt})
			if pass, err := RunContext(t.Context(), cfg); err != nil || pass || lt.Pass || testRunEnd.GetResult() != ocppb.TestRunEnd_FAIL {
				t.Fatalf("RunContext()=(%v,%v) lt.Pass=%v res=%v", pass, err, lt.Pass, testRunEnd.GetResult())
			}
			if lt.chks[0].GetState() != tc.wantState || f.uspMidRetrain != 0 {
				t.Errorf("field state=%v mid=%d, want %v/0", lt.chks[0].GetState(), f.uspMidRetrain, tc.wantState)
			}
			if tc.name == "recordFail" && (f.retrains != 0 || len(f.devCtl2Writes) != 0) {
				t.Errorf("recordFail retrains=%d devCtl2Writes=%v", f.retrains, f.devCtl2Writes)
			}
			if tc.name == "stuckLTOnLaterIteration" && lt.logs[0].GetState() != pb.LinkTrain_PciConfigField_S_LOG {
				t.Errorf("stuckLT log state=%v, want S_LOG", lt.logs[0].GetState())
			}
			raw, err := os.ReadFile(ocpPath)
			if err != nil {
				t.Fatalf("os.ReadFile(%q): %v", ocpPath, err)
			}
			sEnds, tEnds, dIdx, sIdx, eIdx := 0, 0, -1, -1, -1
			var gotVerdict, gotStatus string
			var gotTotal int32
			for idx, dec := 0, json.NewDecoder(strings.NewReader(string(raw))); dec.More(); idx++ {
				var art struct {
					TestStepArtifact struct {
						Diagnosis            *struct{ Verdict string }
						MeasurementSeriesEnd *struct{ TotalCount int32 }
						TestStepEnd          *struct{ Status string }
					}
				}
				if err := dec.Decode(&art); err != nil {
					t.Fatalf("json.Decode(): %v", err)
				}
				switch a := art.TestStepArtifact; {
				case a.Diagnosis != nil:
					dIdx, gotVerdict = idx, a.Diagnosis.Verdict
				case a.MeasurementSeriesEnd != nil:
					sEnds, sIdx, gotTotal = sEnds+1, idx, a.MeasurementSeriesEnd.TotalCount
				case a.TestStepEnd != nil:
					tEnds, eIdx, gotStatus = tEnds+1, idx, a.TestStepEnd.Status
				}
			}
			if sEnds != 1 || tEnds != 1 || dIdx < 0 || dIdx >= sIdx || sIdx >= eIdx || gotStatus != "COMPLETE" || gotTotal != tc.wantTotal || gotVerdict != tc.wantVerdict {
				t.Errorf("OCP ends=(%d,%d) idx=(%d,%d,%d) st=%q tot=%d v=%q", sEnds, tEnds, dIdx, sIdx, eIdx, gotStatus, gotTotal, gotVerdict)
			}
		})
	}
}

type fakeExtCapPort struct {
	longs map[int32]uint32
	words map[int32]uint16
}

func makeMultiDVSECFlexBusPort(fbSta uint16) fakeExtCapPort {
	return fakeExtCapPort{
		longs: map[int32]uint32{
			PcieExtCapStart: (0x140 << 20) | pci.ExtCapIDDVSEC, // Non-CXL vendor DVSEC (0x177d).
			0x104:           (0x00c << 20) | 0x177d,            // Vendor 0x177d, Len 0x0c.
			0x140:           (0x180 << 20) | pci.ExtCapIDDVSEC, // CXL DVSEC ID 0x0008 (Register Locator).
			0x144:           (0x024 << 20) | 0x1e98,            // Vendor 0x1e98, Len 0x24.
			0x180:           (0x1c0 << 20) | pci.ExtCapIDDVSEC, // CXL DVSEC ID 0x0000 (CXL Device).
			0x184:           (0x038 << 20) | 0x1e98,            // Vendor 0x1e98, Len 0x38.
			0x1c0:           (0x000 << 20) | pci.ExtCapIDDVSEC, // CXL Flex Bus Port DVSEC (0x1e98:0x0007).
			0x1c4:           (0x020 << 20) | 0x1e98,            // Vendor 0x1e98, Len 0x20.
		},
		words: map[int32]uint16{
			0x148: 0x0008,
			0x188: 0x0000,
			0x1c8: 0x0007,
			0x1ce: fbSta,
		},
	}
}

type extCapTrace struct {
	reads         []int
	uspMidRetrain int
}

func installExtCapPorts(t *testing.T, f *fakeSpeedStepLink, ports ...fakeExtCapPort) *extCapTrace {
	t.Helper()
	origRL, origRW := pciReadLong, pciReadWord
	t.Cleanup(func() { pciReadLong, pciReadWord = origRL, origRW })
	trace := &extCapTrace{reads: make([]int, len(ports))}
	idx := -1
	record := func() {
		if idx >= 0 && idx < len(trace.reads) {
			trace.reads[idx]++
		}
		if f != nil && idx%2 == 1 && f.lastDspSta&pci.ExpLnkStaTrain != 0 {
			trace.uspMidRetrain++
		}
	}
	pciReadLong = func(dev pci.Dev, addr int32) uint32 {
		if addr >= PcieExtCapStart {
			if addr == PcieExtCapStart {
				idx++
			}
			record()
			if idx >= 0 && idx < len(ports) {
				return ports[idx].longs[addr]
			}
			return 0
		}
		return origRL(dev, addr)
	}
	pciReadWord = func(dev pci.Dev, addr int32) uint16 {
		if addr >= PcieExtCapStart {
			record()
			if idx >= 0 && idx < len(ports) {
				return ports[idx].words[addr]
			}
			return 0
		}
		return origRW(dev, addr)
	}
	return trace
}

func TestFindCXLFlexBusDVSEC(t *testing.T) {
	tests := []struct {
		name     string
		port     fakeExtCapPort
		wantOff  int32
		wantCode TrainErrorCode
		wantSub  string
	}{
		{name: "multi-DVSEC finds 0x1e98:0x0007 after non-CXL and non-FlexBus DVSECs", port: makeMultiDVSECFlexBusPort(0x0026), wantOff: 0x1c0},
		{name: "no ext caps at 0x100", port: fakeExtCapPort{}, wantOff: 0},
		{
			name: "only non-CXL and non-FlexBus DVSECs",
			port: fakeExtCapPort{
				longs: map[int32]uint32{0x100: (0x140 << 20) | pci.ExtCapIDDVSEC, 0x104: (0x010 << 20) | 0x177d, 0x140: pci.ExtCapIDDVSEC, 0x144: (0x020 << 20) | 0x1e98},
				words: map[int32]uint16{0x148: 0x0008},
			},
			wantOff: 0,
		},
		{name: "ext-cap header 0xFFFFFFFF", port: fakeExtCapPort{longs: map[int32]uint32{0x100: 0xFFFFFFFF}}, wantCode: ErrLinkDown, wantSub: "0xFFFFFFFF"},
		{name: "DVSEC header 1 0xFFFFFFFF", port: fakeExtCapPort{longs: map[int32]uint32{0x100: pci.ExtCapIDDVSEC, 0x104: 0xFFFFFFFF}}, wantCode: ErrLinkDown, wantSub: "DVSEC header 1"},
		{name: "DVSEC header 2 0xFFFF", port: fakeExtCapPort{longs: map[int32]uint32{0x100: pci.ExtCapIDDVSEC, 0x104: (0x020 << 20) | 0x1e98}, words: map[int32]uint16{0x108: 0xFFFF}}, wantCode: ErrLinkDown, wantSub: "DVSEC header 2"},
		{name: "ext-cap loop", port: fakeExtCapPort{longs: map[int32]uint32{0x100: (0x140 << 20) | 0x0001, 0x140: (0x100 << 20) | 0x0002}}, wantCode: ErrCapChainLoop, wantSub: "loops at 0x100"},
		{name: "unaligned ext-cap pointer", port: fakeExtCapPort{longs: map[int32]uint32{0x100: (0x141 << 20) | 0x0001}}, wantCode: ErrCapChainUnaligned, wantSub: "unaligned pointer"},
		{name: "out-of-range ext-cap pointer", port: fakeExtCapPort{longs: map[int32]uint32{0x100: (0x080 << 20) | 0x0001}}, wantSub: "offset out of range"},
		{name: "truncated Flex Bus Port DVSEC Len < 0x10", port: fakeExtCapPort{longs: map[int32]uint32{0x100: pci.ExtCapIDDVSEC, 0x104: (0x00c << 20) | 0x1e98}, words: map[int32]uint16{0x108: 0x0007}}, wantSub: "truncated length"},
		{name: "truncated CXL DVSEC Len < 0x0a", port: fakeExtCapPort{longs: map[int32]uint32{0x100: pci.ExtCapIDDVSEC, 0x104: (0x008 << 20) | 0x1e98}}, wantSub: "truncated length"},
		{name: "DVSEC exceeds 4KiB config space", port: fakeExtCapPort{longs: map[int32]uint32{0x100: (0xff8 << 20) | 0x0001, 0xff8: pci.ExtCapIDDVSEC}}, wantSub: "exceeds extended config space"},
		{
			name: "Flex Bus Port DVSEC at 0xff4 exceeds 4KiB config space",
			port: fakeExtCapPort{
				longs: map[int32]uint32{0x100: (0xff4 << 20) | 0x0001, 0xff4: pci.ExtCapIDDVSEC, 0xff8: (0x020 << 20) | 0x1e98},
				words: map[int32]uint16{0xffc: 0x0007},
			},
			wantSub: "CXL Flex Bus Port DVSEC at 0xff4 on device none exceeds extended config space",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			installExtCapPorts(t, nil, tc.port)
			got, err := findCXLFlexBusDVSEC(pci.Dev{})
			if tc.wantSub == "" {
				if err != nil || got != tc.wantOff {
					t.Fatalf("findCXLFlexBusDVSEC() = (0x%x, %v), want (0x%x, nil)", got, err, tc.wantOff)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("findCXLFlexBusDVSEC() err = %v, want substring %q", err, tc.wantSub)
			}
			if tc.wantCode != ErrNone && !errors.Is(err, &TrainError{Code: tc.wantCode}) {
				t.Errorf("findCXLFlexBusDVSEC() err = %v, want TrainError{%v}", err, tc.wantCode)
			}
		})
	}
}

func TestSpeedStepCXLGuard(t *testing.T) {
	cxlPort := makeMultiDVSECFlexBusPort
	assertNoWrites := func(t *testing.T, f *fakeSpeedStepLink) {
		t.Helper()
		if len(f.tlsWrites) != 0 || f.retrains != 0 || len(f.otherWrites) != 0 || len(f.devCtl2Writes) != 0 {
			t.Errorf("wrote config space (tls=%#04x retrains=%d devCtl2=%v other=%#x), want none", f.tlsWrites, f.retrains, f.devCtl2Writes, f.otherWrites)
		}
	}
	if got := portBDF(pci.Dev{}, ""); got != "none" {
		t.Errorf(`portBDF(invalid, "") = %q, want "none"`, got)
	}

	t.Run("rejects active CXL below Gen 3 across FBSta bits, roles, and step configs", func(t *testing.T) {
		roles := []struct {
			name, role, bdf string
			ports           func(uint16) []fakeExtCapPort
		}{
			{"DSP", "DSP", "0000:01:01.0", func(s uint16) []fakeExtCapPort { return []fakeExtCapPort{cxlPort(s), {}} }},
			{"USP", "USP", "0000:02:00.0", func(s uint16) []fakeExtCapPort { return []fakeExtCapPort{{}, cxlPort(s)} }},
			{"Both", "DSP", "0000:01:01.0", func(s uint16) []fakeExtCapPort { return []fakeExtCapPort{cxlPort(s), cxlPort(s)} }},
		}
		stepCases := []struct {
			name    string
			steps   []int32
			wantGen string
		}{
			{"1-3-4-5", []int32{1, 3, 4, 5}, "Gen 1"},
			{"2-5", []int32{2, 5}, "Gen 2"},
		}
		for _, fbSta := range []uint16{0x0026, 0x0001, 0x0002, 0x0004} {
			for _, rc := range roles {
				for _, sc := range stepCases {
					t.Run(fmt.Sprintf("FBSta=%#04x/%s/%s", fbSta, rc.name, sc.name), func(t *testing.T) {
						f := newGen5FakeLink(t)
						installExtCapPorts(t, f, rc.ports(fbSta)...)
						err := newSpeedStepLinktest(sc.steps...).speedStep()
						if !errors.Is(err, &TrainError{Code: ErrInvalidSpeedStep}) {
							t.Fatalf("speedStep() err = %v, want ErrInvalidSpeedStep", err)
						}
						for _, sub := range []string{rc.role, rc.bdf, fmt.Sprintf("0x%04x", fbSta), sc.wantGen} {
							if !strings.Contains(err.Error(), sub) {
								t.Errorf("speedStep() err = %q, want substring %q", err.Error(), sub)
							}
						}
						assertNoWrites(t, f)
					})
				}
			}
		}
	})

	t.Run("allows Gen3+ on active CXL and <Gen3 on pure-PCIe or FBSta=0", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			ports          []fakeExtCapPort
			steps          []int32
			stubHeaderType bool
		}{
			{"active CXL allows [3,4,5]", []fakeExtCapPort{cxlPort(0x0026), cxlPort(0x0026)}, []int32{3, 4, 5}, false},
			{"pure-PCIe on CXL RP (FBSta=0) allows [1,3,4,5]", []fakeExtCapPort{cxlPort(0x0000), cxlPort(0x0000)}, []int32{1, 3, 4, 5}, false},
			{"no DVSEC at 0x100 allows [1,3,4,5]", []fakeExtCapPort{{}, {}}, []int32{1, 3, 4, 5}, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newGen5FakeLink(t)
				installExtCapPorts(t, f, tc.ports...)
				if tc.stubHeaderType {
					// Return PCI Header Type 0x01 (Type 1 bridge) at 0x0e so ignoring dvsecOff == 0 falsely trips FBSta[0].
					origRW := pciReadWord
					pciReadWord = func(dev pci.Dev, addr int32) uint16 {
						if addr == 0x0e {
							return 0x0001
						}
						return origRW(dev, addr)
					}
				}
				if err := newSpeedStepLinktest(tc.steps...).speedStep(); err != nil {
					t.Fatalf("speedStep() unexpected error: %v", err)
				}
				if f.retrains != len(tc.steps) {
					t.Errorf("retrains = %d, want %d", f.retrains, len(tc.steps))
				}
			})
		}
	})

	t.Run("propagates FBSta=0xFFFF and broken chain errors with zero writes", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			port     fakeExtCapPort
			wantCode TrainErrorCode
			wantSub  string
		}{
			{"FBSta 0xFFFF", cxlPort(0xFFFF), ErrLinkDown, "at 0x1ce read 0xffff"},
			{"ext-cap 0xFFFFFFFF", fakeExtCapPort{longs: map[int32]uint32{0x100: 0xFFFFFFFF}}, ErrLinkDown, "0xFFFFFFFF"},
			{"ext-cap loop", fakeExtCapPort{longs: map[int32]uint32{0x100: (0x140 << 20) | 0x0001, 0x140: (0x100 << 20) | 0x0002}}, ErrCapChainLoop, "loops at 0x100"},
			{"unaligned ext-cap", fakeExtCapPort{longs: map[int32]uint32{0x100: (0x141 << 20) | 0x0001}}, ErrCapChainUnaligned, "unaligned pointer"},
			{"out-of-range ext-cap", fakeExtCapPort{longs: map[int32]uint32{0x100: (0x080 << 20) | 0x0001}}, ErrNone, "offset out of range"},
			{"truncated DVSEC", fakeExtCapPort{longs: map[int32]uint32{0x100: pci.ExtCapIDDVSEC, 0x104: (0x00c << 20) | 0x1e98}, words: map[int32]uint16{0x108: 0x0007}}, ErrNone, "truncated length"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newGen5FakeLink(t)
				installExtCapPorts(t, f, tc.port, fakeExtCapPort{})
				err := newSpeedStepLinktest(1, 3, 4, 5).speedStep()
				if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
					t.Fatalf("speedStep() err = %v, want substring %q", err, tc.wantSub)
				}
				if tc.wantCode != ErrNone && !errors.Is(err, &TrainError{Code: tc.wantCode}) {
					t.Errorf("speedStep() err = %v, want TrainError{%v}", err, tc.wantCode)
				}
				assertNoWrites(t, f)
			})
		}
	})

	t.Run("RunContext rejects link 2 active CXL upfront without mutating link 1", func(t *testing.T) {
		f, _ := newCTOFakeLink(t)
		lt1, lt2 := newSpeedStepLinktest(1, 3, 4, 5), newSpeedStepLinktest(1, 3, 4, 5)
		lt1.Cfg.Iterations, lt2.Cfg.Iterations = 1, 1
		lt2.Cfg.DspBdf, lt2.Cfg.UspBdf = proto.String("0000:03:01.0"), proto.String("0000:04:00.0")
		installExtCapPorts(t, f, cxlPort(0x0000), cxlPort(0x0000), cxlPort(0x0000), cxlPort(0x0026))
		stubLinkTrainEnv(t, []*Linktest{lt1, lt2})
		ocpStarted := false
		ocpTestRunStart = func(*pb.LinkTrain) { ocpStarted = true }
		cfg := &pb.LinkTrain{
			LinkTarget:        &pb.PcieLinkTarget{AllLinks: proto.Bool(true)},
			Method:            pb.LinkTrain_M_SPEED_STEP,
			SpeedStep:         &pb.LinkTrain_SpeedStepConfig{Speeds: []int32{1, 3, 4, 5}},
			CompletionTimeout: pb.LinkTrain_CTO_MS260_TO_MS900,
		}
		pass, err := RunContext(t.Context(), cfg)
		if pass || !errors.Is(err, &TrainError{Code: ErrInvalidSpeedStep}) {
			t.Fatalf("RunContext() = (%v, %v), want (false, ErrInvalidSpeedStep)", pass, err)
		}
		for _, sub := range []string{"USP", "0000:04:00.0", "0x0026", "Gen 1"} {
			if !strings.Contains(err.Error(), sub) {
				t.Errorf("RunContext() err = %q, want substring %q", err.Error(), sub)
			}
		}
		if ocpStarted {
			t.Error("ocpTestRunStart was called despite upfront CXL guard rejection")
		}
		assertNoWrites(t, f)
	})

	t.Run("empty steps fails via supportedSpeedSteps without CXL DVSEC scan or writes", func(t *testing.T) {
		f := newGen5FakeLink(t)
		trace := installExtCapPorts(t, f, cxlPort(0x0026), cxlPort(0x0026))
		err := newSpeedStepLinktest().speedStep()
		if !errors.Is(err, &TrainError{Code: ErrInvalidSpeedStep}) || !strings.Contains(err.Error(), "none of the speed steps []") {
			t.Fatalf("speedStep() err = %v, want ErrInvalidSpeedStep from supportedSpeedSteps", err)
		}
		if trace.reads[0] != 0 || trace.reads[1] != 0 {
			t.Errorf("ext-cap reads = %v, want [0 0]", trace.reads)
		}
		assertNoWrites(t, f)
	})

	t.Run("RunContext gates USP CXL ext-cap scan on DSP L0", func(t *testing.T) {
		cfg := &pb.LinkTrain{
			LinkTarget: &pb.PcieLinkTarget{AllLinks: proto.Bool(true)},
			Method:     pb.LinkTrain_M_SPEED_STEP,
			SpeedStep:  &pb.LinkTrain_SpeedStepConfig{Speeds: []int32{1, 3, 4, 5}},
		}
		t.Run("DL_Active=0 returns ErrLinkDown with zero USP ext-cap reads", func(t *testing.T) {
			f := newGen5FakeLink(t)
			f.down = true
			trace := installExtCapPorts(t, f, cxlPort(0x0000), cxlPort(0x0026))
			lt := newSpeedStepLinktest(1, 3, 4, 5)
			lt.Cfg.Iterations = 1
			stubLinkTrainEnv(t, []*Linktest{lt})
			ocpStarted := false
			ocpTestRunStart = func(*pb.LinkTrain) { ocpStarted = true }
			pass, err := RunContext(t.Context(), cfg)
			if pass || !errors.Is(err, &TrainError{Code: ErrLinkDown}) {
				t.Fatalf("RunContext() = (%v, %v), want (false, ErrLinkDown)", pass, err)
			}
			if trace.reads[1] != 0 || f.uspReads != 0 || ocpStarted {
				t.Errorf("uspExtReads=%d uspReads=%d ocpStarted=%v, want 0/0/false", trace.reads[1], f.uspReads, ocpStarted)
			}
			assertNoWrites(t, f)
		})
		t.Run("stuck LT=1 returns ErrLinkUpTimeout with zero USP ext-cap reads", func(t *testing.T) {
			f := newGen5FakeLink(t)
			f.constDsp = pci.ExpLnkStaDLActive | pci.ExpLnkStaTrain | 5
			f.lastDspSta = f.constDsp
			trace := installExtCapPorts(t, f, cxlPort(0x0000), cxlPort(0x0026))
			lt := newSpeedStepLinktest(1, 3, 4, 5)
			lt.linkUpTimeout = 5 * time.Millisecond
			lt.Cfg.Iterations = 1
			stubLinkTrainEnv(t, []*Linktest{lt})
			pass, err := RunContext(t.Context(), cfg)
			if pass || !errors.Is(err, &TrainError{Code: ErrLinkUpTimeout}) {
				t.Fatalf("RunContext() = (%v, %v), want (false, ErrLinkUpTimeout)", pass, err)
			}
			if trace.reads[1] != 0 || trace.uspMidRetrain != 0 || f.uspReads != 0 {
				t.Errorf("uspExtReads=%d mid=%d uspReads=%d, want 0/0/0", trace.reads[1], trace.uspMidRetrain, f.uspReads)
			}
			assertNoWrites(t, f)
		})
		t.Run("transient LT=1 waits for L0 before scanning active CXL USP", func(t *testing.T) {
			f := newGen5FakeLink(t)
			f.lastDspSta = pci.ExpLnkStaDLActive | pci.ExpLnkStaTrain | 5
			f.queue = []uint16{pci.ExpLnkStaDLActive | pci.ExpLnkStaTrain | 5, pci.ExpLnkStaDLActive | pci.ExpLnkStaTrain | 5, pci.ExpLnkStaDLActive | 5}
			trace := installExtCapPorts(t, f, cxlPort(0x0000), cxlPort(0x0026))
			lt := newSpeedStepLinktest(1, 3, 4, 5)
			lt.Cfg.Iterations = 1
			stubLinkTrainEnv(t, []*Linktest{lt})
			pass, err := RunContext(t.Context(), cfg)
			if pass || !errors.Is(err, &TrainError{Code: ErrInvalidSpeedStep}) {
				t.Fatalf("RunContext() = (%v, %v), want (false, ErrInvalidSpeedStep)", pass, err)
			}
			if trace.uspMidRetrain != 0 || trace.reads[1] == 0 || f.dspReads != 3 || f.uspMidRetrain != 0 {
				t.Errorf("uspMidRetrain=%d uspExtReads=%d dspReads=%d f.uspMidRetrain=%d, want 0/>0/3/0",
					trace.uspMidRetrain, trace.reads[1], f.dspReads, f.uspMidRetrain)
			}
			assertNoWrites(t, f)
		})
	})
}

func TestTrainLoopRetainsInitialSpeedOnRetrain(t *testing.T) {
	tests := []struct {
		name    string
		method  pb.LinkTrain_Method
		hasLBNC bool
	}{
		{name: "retrain_default_lbnc", method: pb.LinkTrain_M_RETRAIN_DEFAULT, hasLBNC: true},
		{name: "retrain_default_no_lbnc", method: pb.LinkTrain_M_RETRAIN_DEFAULT, hasLBNC: false},
		{name: "retrain_with_eq_lbnc", method: pb.LinkTrain_M_RETRAIN_WITH_EQ, hasLBNC: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newOCPTestLink(t)
			f.secCapOffset = fakeSecCap
			if tc.hasLBNC {
				f.dspLnkCap = pci.ExpLnkCapLBNC
			}

			speed := uint16(5)
			bwmgmt := false
			retrains := 0
			postReads := 0
			origRead, origWrite := pciReadWord, pciWriteWord
			pciWriteWord = func(d pci.Dev, addr int32, val uint16) {
				if addr == fakeDspCap+pci.ExpLnkSta && val&pci.ExpLnkStaBWMgmt != 0 {
					bwmgmt = false
					return
				}
				if addr == fakeDspCap+pci.ExpLnkCtl && val&pci.ExpLnkCtlRetrain != 0 {
					retrains++
					postReads = 0
					speed = 4
					bwmgmt = tc.hasLBNC
					return
				}
				origWrite(d, addr, val)
			}
			pciReadWord = func(d pci.Dev, addr int32) uint16 {
				switch addr {
				case fakeDspCap + pci.ExpLnkSta:
					if retrains == 2 {
						postReads++
						// Stay at Gen4 for 4 reads so an early polling exit (1 poll + 1 check read)
						// still observes Gen4 and fails the post-iteration speed check.
						if postReads >= 5 {
							speed = 5
						}
					}
					sta := pci.ExpLnkStaDLActive | speed
					if bwmgmt {
						sta |= pci.ExpLnkStaBWMgmt
					}
					return sta
				case fakeUspCap + pci.ExpLnkSta:
					return pci.ExpLnkStaDLActive | speed
				default:
					return origRead(d, addr)
				}
			}

			lt := &Linktest{
				uspPCIeCapOffset:       fakeUspCap,
				dspPCIeCapOffset:       fakeDspCap,
				linkStatusPollInterval: time.Millisecond,
				linkUpTimeout:          50 * time.Millisecond,
				linkUpStableDelay:      time.Millisecond,
				chks:                   []*pb.LinkTrain_PciConfigField{newSpeedCheckField(pb.LinkTrain_PciConfigField_S_CHECK)},
				Cfg: &pb.LinkTrain{
					UspBdf:     proto.String("0000:02:00.0"),
					DspBdf:     proto.String("0000:01:01.0"),
					Method:     tc.method,
					Iterations: 2,
					Continue:   proto.Bool(true),
				},
			}
			trainLoop(t.Context(), lt)
			if lt.Pass || lt.Cfg.GetPassCount() != 1 || lt.Cfg.GetFailCount() != 1 || retrains != 2 || postReads < 5 {
				t.Errorf("trainLoop(%s, hasLBNC=%v): pass=%v passCount=%d failCount=%d retrains=%d postReads=%d, want false/1/1/2/>=5",
					tc.method, tc.hasLBNC, lt.Pass, lt.Cfg.GetPassCount(), lt.Cfg.GetFailCount(), retrains, postReads)
			}
		})
	}
}

func TestTrainLoopRetainsInitialSpeedOnReenable(t *testing.T) {
	newOCPTestLink(t)
	lnkctl := uint16(0x0040)
	disabled := false
	reenables := 0
	postReads := 0
	speed := uint16(5)
	origRead, origWrite := pciReadWord, pciWriteWord
	pciWriteWord = func(d pci.Dev, addr int32, val uint16) {
		if addr == fakeDspCap+pci.ExpLnkCtl {
			lnkctl = val
			nowDisabled := val&pci.ExpLnkCtlDisable != 0
			if disabled && !nowDisabled {
				reenables++
				postReads = 0
				speed = 4
			}
			disabled = nowDisabled
			return
		}
		origWrite(d, addr, val)
	}
	pciReadWord = func(d pci.Dev, addr int32) uint16 {
		switch addr {
		case fakeDspCap + pci.ExpLnkCtl:
			return lnkctl
		case fakeDspCap + pci.ExpLnkSta:
			if disabled {
				return 0
			}
			if reenables == 2 {
				postReads++
				// Stay at Gen4 for 4 reads so an early polling exit (1 poll + 1 check read)
				// still observes Gen4 and fails the post-iteration speed check.
				if postReads >= 5 {
					speed = 5
				}
			}
			return pci.ExpLnkStaDLActive | speed
		case fakeUspCap + pci.ExpLnkSta:
			if disabled {
				return lnkdownUspLnkSta
			}
			return pci.ExpLnkStaDLActive | speed
		default:
			return origRead(d, addr)
		}
	}

	lt := &Linktest{
		uspPCIeCapOffset:         fakeUspCap,
		dspPCIeCapOffset:         fakeDspCap,
		reenableWaitAfterDisable: time.Millisecond,
		linkStatusPollInterval:   time.Millisecond,
		linkUpTimeout:            50 * time.Millisecond,
		linkUpStableDelay:        time.Millisecond,
		linkDownTimeout:          50 * time.Millisecond,
		chks:                     []*pb.LinkTrain_PciConfigField{newSpeedCheckField(pb.LinkTrain_PciConfigField_S_CHECK)},
		Cfg: &pb.LinkTrain{
			UspBdf:     proto.String("0000:02:00.0"),
			DspBdf:     proto.String("0000:01:01.0"),
			Method:     pb.LinkTrain_M_REENABLE,
			Iterations: 2,
			Continue:   proto.Bool(true),
		},
	}
	trainLoop(t.Context(), lt)
	if lt.Pass || lt.Cfg.GetPassCount() != 1 || lt.Cfg.GetFailCount() != 1 || reenables != 2 || postReads < 5 {
		t.Errorf("trainLoop(M_REENABLE): pass=%v passCount=%d failCount=%d reenables=%d postReads=%d, want false/1/1/2/>=5",
			lt.Pass, lt.Cfg.GetPassCount(), lt.Cfg.GetFailCount(), reenables, postReads)
	}
}

func TestTrainLoopRetainsInitialSpeedOnSBR(t *testing.T) {
	origTeardown := Teardownwait
	Teardownwait = time.Millisecond
	t.Cleanup(func() { Teardownwait = origTeardown })

	tests := []struct {
		name        string
		secondSpeed uint16
		wantPass    int32
		wantFail    int32
	}{
		{name: "stays_downgraded", secondSpeed: 4, wantPass: 0, wantFail: 2},
		{name: "recovers_to_initial_speed", secondSpeed: 5, wantPass: 1, wantFail: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			newOCPTestLink(t)
			bridgeCtl := uint16(0)
			resets := 0
			speed := uint16(5)
			origRead, origWrite := pciReadWord, pciWriteWord
			pciWriteWord = func(d pci.Dev, addr int32, val uint16) {
				if addr == pci.RegBridgeCtl {
					if bridgeCtl&pci.BridgeCtlBusReset != 0 && val&pci.BridgeCtlBusReset == 0 {
						resets++
						speed = tc.secondSpeed
						if resets == 1 {
							speed = 4
						}
					}
					bridgeCtl = val
					return
				}
				origWrite(d, addr, val)
			}
			pciReadWord = func(d pci.Dev, addr int32) uint16 {
				switch addr {
				case pci.RegBridgeCtl:
					return bridgeCtl
				case fakeDspCap + pci.ExpLnkSta, fakeUspCap + pci.ExpLnkSta:
					return pci.ExpLnkStaDLActive | speed
				default:
					return origRead(d, addr)
				}
			}

			// Omit chks so secondaryBusReset must enforce the initial Gen5 speed directly.
			lt := &Linktest{
				uspPCIeCapOffset: fakeUspCap,
				dspPCIeCapOffset: fakeDspCap,
				sbrWaitTrainTime: time.Millisecond,
				Cfg: &pb.LinkTrain{
					UspBdf:     proto.String("0000:02:00.0"),
					DspBdf:     proto.String("0000:01:01.0"),
					Method:     pb.LinkTrain_M_SBR,
					Iterations: 2,
					Continue:   proto.Bool(true),
				},
			}
			trainLoop(t.Context(), lt)
			if lt.Pass || lt.Cfg.GetPassCount() != tc.wantPass || lt.Cfg.GetFailCount() != tc.wantFail || resets != 2 {
				t.Errorf("trainLoop(M_SBR, secondSpeed=%d): pass=%v passCount=%d failCount=%d resets=%d, want false/%d/%d/2",
					tc.secondSpeed, lt.Pass, lt.Cfg.GetPassCount(), lt.Cfg.GetFailCount(), resets, tc.wantPass, tc.wantFail)
			}
		})
	}
}

func TestTrainLoopSpeedStepRestoresInitialSpeed(t *testing.T) {
	f, _ := newOCPTestLink(t)
	f.refuse = map[uint16]bool{5: true}
	step3Writes := 0
	origWrite := pciWriteWord
	pciWriteWord = func(d pci.Dev, addr int32, val uint16) {
		if addr == fakeDspCap+pci.ExpLnkCtl2 && val&pci.ExpLnkCtl2TargetSpeedMask == 3 {
			step3Writes++
			if step3Writes == 2 {
				f.refuse[5] = false
			}
		}
		origWrite(d, addr, val)
	}

	lt := newSpeedStepLinktest(3, 4)
	lt.Cfg.Iterations = 2
	lt.Cfg.Continue = proto.Bool(true)
	lt.linkUpTimeout = 20 * time.Millisecond
	lt.speedStepTimeout = 20 * time.Millisecond
	trainLoop(t.Context(), lt)
	if lt.Pass || lt.Cfg.GetPassCount() != 1 || lt.Cfg.GetFailCount() != 1 || f.speed != 5 {
		t.Errorf("trainLoop(M_SPEED_STEP [3,4]): pass=%v passCount=%d failCount=%d speed=%d, want false/1/1/5",
			lt.Pass, lt.Cfg.GetPassCount(), lt.Cfg.GetFailCount(), f.speed)
	}
}

func TestTrainLoopSpeedStepValidatesFirstStepAgainstLiveSpeed(t *testing.T) {
	f, _ := newOCPTestLink(t)
	f.refuse = map[uint16]bool{5: true}

	lt := newSpeedStepLinktest(4, 5)
	lt.Cfg.Iterations = 2
	lt.Cfg.Continue = proto.Bool(true)
	lt.linkUpTimeout = 20 * time.Millisecond
	lt.speedStepTimeout = 20 * time.Millisecond
	trainLoop(t.Context(), lt)
	// Iteration 0 performs 3 retrains (step 4, refused step 5, refused restore to 5).
	// Iteration 1 starts at Gen4 and must reject step 4 without retraining.
	if lt.Pass || lt.Cfg.GetPassCount() != 0 || lt.Cfg.GetFailCount() != 2 || f.retrains != 3 {
		t.Errorf("trainLoop(M_SPEED_STEP [4,5]): pass=%v passCount=%d failCount=%d retrains=%d, want false/0/2/3",
			lt.Pass, lt.Cfg.GetPassCount(), lt.Cfg.GetFailCount(), f.retrains)
	}
}

func TestTrainLoopInitialSpeedReadFailure(t *testing.T) {
	tests := []struct {
		name        string
		down        bool
		constDsp    uint16
		wantVerdict string
		wantFail    int32
	}{
		{name: "link_down", down: true, wantVerdict: deviceUnresponsiveVerdict, wantFail: 0},
		{name: "stuck_in_training", constDsp: pci.ExpLnkStaDLActive | pci.ExpLnkStaTrain | 5, wantVerdict: "ltt-initial-checking-failed", wantFail: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, ocpPath := newCTOFakeLink(t)
			f.down = tc.down
			f.constDsp = tc.constDsp
			lt := newCTOLT(1, false)
			// Distinct from Gen5 in stuck_in_training; trainLoop must reset it on entry.
			lt.initialSpeed = 3
			lt.linkUpTimeout = 10 * time.Millisecond
			trainLoop(t.Context(), lt)

			gotVerdict := ""
			for _, a := range parseOCPArtifacts(t, ocpPath) {
				if a.TestStepArtifact.Diagnosis.Verdict != "" {
					gotVerdict = a.TestStepArtifact.Diagnosis.Verdict
				}
			}
			if lt.Pass || lt.Cfg.GetFailCount() != tc.wantFail || f.retrains != 0 || len(f.devCtl2Writes) != 0 || lt.initialSpeed != 0 || gotVerdict != tc.wantVerdict {
				t.Errorf("trainLoop(down=%v, constDsp=0x%04x): pass=%v fail=%d retrains=%d devCtl2Writes=%v initialSpeed=%d verdict=%q, want false/%d/0/[]/0/%q",
					tc.down, tc.constDsp, lt.Pass, lt.Cfg.GetFailCount(), f.retrains, f.devCtl2Writes, lt.initialSpeed, gotVerdict, tc.wantFail, tc.wantVerdict)
			}
		})
	}
}
