# PCIe-LMT (PCIe Lane Margin Test)
> ## sidedish: [PCIe-LTT](ltt/README.md) (Link Training Test)

\
\
The LMT (Lane Margin Test) checks the signal quality of the PCIe link. The test
utilizes the PCIe Lane Margining at Receiver (LMR) feature. The LMR is specified
in PCIe Base Spec 5.0 sections 4.2.13, 7.7.7 and 8.4.4 (and Rev 6.4 sections
4.2.18, 7.7.10 and 8.4.4). The LMR samples bits at each offset away from
the eye center and checks against the expected value at the eye center. This
test explores the error rate both timing-wise and voltage-wise. Here's a
[PCIe LMT Overview presentation](https://docs.google.com/presentation/d/1a5xyykoV7n4HS6U9ag1mB2jeEvyaLT4BICTSh0fEqXA)

## Features
### PCI-SIG LMR spec support:
- Supports both timing and voltage margining
- Supports retimer receivers
- Works with or without independent-error-sampler
- Supports both sample count and sample rate reporting methods
- HTML test report with margin plot.

### Performance:
- Lane-parallel-margining for speed when independent-error-sampler presents
- Link-parallel-margining for speed
- Golang tool engine; Protobuf test spec and result. 

### Use cases and compatibility:
- Target offset pass-fail testing, or
- Eye scan with offset sweep: Start|Target|Step
- Eye-size checking or Eye-corner offset checking
- [OCP-Diag](https://github.com/opencomputeproject/ocp-diag-core/tree/main/json_spec) compliant artifact streaming
- Supports both x86 and ARM
- Linux-only: LMT uses the pciutils lib, which is behind the lspci and setpci tools.

A [lmt.proto](lmt.proto) specifies all aspects of the test, as well as logging the test result. The
top-level `LinkMargin` message specifies the PCIe link(s) to test through
`link_target` (`PcieLinkTarget`), which selects links by the vendor IDs, device
IDs, and BDFs of both the upstream port (`usp_vendor_id`, `usp_device_ids`,
`usp_bdfs`) and downstream port (`dsp_vendor_id`, `dsp_device_ids`, `dsp_bdfs`)
ends of each link (all set fields are ANDed and unset fields or empty lists act
as wildcards). At least one of these six filter fields must be set, either in
the spec or through the
`-vendor_id`, `-device_id`, `-bus` or `-bdf` flags: a
spec without any filter fails before any link is touched, unless `link_target`
sets `all_links: true` to explicitly test every eligible link. Each receiver point
(upstream port, downstream port, retimers) has a timing spec and/or a voltage
spec. For production testing, the test spec sets a target offset, a sample count
(or in terms of a minimum dwell time), and an error limit. The margining passes
if the error count is within the limit after checking the specified number of
bits at the timing/voltage offset. In characterization usage, the test steps
through incremental offsets and records the error rates. The test generates a
result.html graphical test report along with the result.pbtxt raw test data.

<img src="lmt_plot_screenshot.png" align="center" />

## Contributing

See [`CONTRIBUTING.md`](CONTRIBUTING.md) for details.

## License

Apache 2.0; see [`LICENSE`](LICENSE) for details.

## Disclaimer

This project is not an official Google project. It is not supported by
Google and Google specifically disclaims all warranties as to its quality,
merchantability, or fitness for a particular purpose.

## History
Version: 0.1 : demo
Version: 1.0 : Not user friendly yet, but useful to those who understand it.

## Build and Run Commands:
```
bazel build -c opt :lmt

bazel build //:lmt --define pci_link=dynamic

export USE_BAZEL_VERSION=7.5.0
bazel build -c opt :lmt \
  --platforms=@io_bazel_rules_go//go/toolchain:linux_arm64_cgo  # ARM support


bazel-bin/lmt_/lmt \
  -alsologtostderr -v=0 \
  -spec=dut_lmt_spec.pbtxt \
  -result=dut_lmt_result.pbtxt \
  -ocp_pipe=dut_lmt_ocp.json \
  -vendor_id=0x1000 -device_id=0xC030 \
  -bus=0x81,0xa1,0x63
```

## Bazel Compatibility

This project defaults to **Bazel 7.5.0** (via `USE_BAZEL_VERSION` in test scripts) to support ARM cross-compilation out of the box.

If you wish to use **Bazel 9+**:
1. Open `MODULE.bazel`.
2. Comment out the `toolchains_arm_gnu` dependency and registration (the "ARM cross compilation toolchains" section) due to incompatibility.
3. You will be able to build for x86 using Bazel 9+, but ARM cross-compilation will be disabled.


## Test Spec and Result Examples
Refer to [lmt.proto](lmt.proto).

Link target filter (all set fields are ANDed; unset fields and empty lists act
as wildcards; `usp_device_ids` / `dsp_device_ids` match any of the listed device
IDs; at least one field must be set unless `all_links: true` is set):

```
link_target: {
  usp_vendor_id: 0x1000
  usp_device_ids: 0xc030
  usp_bdfs: "0000:81:00.0"
  usp_bdfs: "0000:a1:00.0"
  dsp_vendor_id: 0x8086
  dsp_device_ids: [0x352a, 0x352c]
  dsp_bdfs: "0000:80:01.0"
  dsp_bdfs: "0000:a0:01.0"
}
```

To deliberately test every eligible link in the system:

```
link_target: {
  all_links: true
}
```

Test spec for eye-corner-scan:

```
test_specs: {
  aspect: M_VOLTAGE
  receiver: R_RTD_C3
  samples: 110 # log2(bits/3)
  dwell: 10  # seconds
  error_limit: 10  # max 63
  start_offset: 4
  step: 1
  # target_offset: 20
  # lane_number: 0
  eye_size: 0.050
}
```
Test spec for eye-size check (`eye_size` in UI/V or `eye_size_steps` in total
steps across both sides; mutually exclusive on input):

```
test_specs: {
  aspect: M_TIMING
  receiver: R_RTD_C3
  samples: 110
  dwell: 10
  error_limit: 10
  eye_size_steps: 14  # or eye_size: 0.400
}
```

On each tested lane's aligned `tspec`/`vspec`, `eye_size_steps` is always
populated with the resolved integer step threshold. Lane results report
`eye_width_steps` and `eye_height_steps` alongside `eye_width` and `eye_height`
(left unset when no valid passing eye is measured).

Test spec for pass-fail:

```
test_specs: {
  aspect: M_TIMING
  receiver: R_USP_F6
  samples: 100  # 10^(samples/10) bits
  dwell: 3  # seconds
  error_limit: 1
  target_offset: 10  # 31/50%*15%=10
}
```

LMR parameters read from PHY hardware:

```
lane_parameter:  {
  num_timing_steps:  31
  max_timing_offset:  50
  ind_left_right_timing:  true
  voltage_supported:  true
  num_voltage_steps:  127
  max_voltage_offset:  49
  ind_up_down_voltage:  true
  ind_error_sampler:  true
  max_lanes:  15
}
```

Margin result:

```
timing_margins:  {
  direction:  D_RIGHT
  steps:  2
  status:  S_MARGINING
  sample_count:  112
  percent_ui:  0.057142857
}
voltage_margins:  {
  direction:  D_DOWN
  steps:  32
  status:  S_ERROR_OUT
  error_count:  12
  sample_count:  95
  voltage:  0.12346457
}
```

## Gen6 LMR & Spec Notes

- **Status polling interval**: LMT polls `Margining Lane Status` every `500 µs` (`3.2E7` bits at 64 GT/s) to minimize dwell overshoot and improve `S_ERROR_OUT` dwell-time granularity.
- **Parallel vs. sequential lane margining**: Lanes run in parallel only when `ind_error_sampler` is `true`. When `ind_error_sampler` is `false`, LMT margins lanes sequentially (round-robin, one point per lane) because Link Recovery error events are link-wide (PCIe Base Spec 6.4 §4.2.18.2) and concurrent margining can contaminate other lanes.
- **Sample reporting method**: Per PCIe Base Spec §8.4.4, `sample_reporting_method = true` (sampling rate) and `false` (`MSampleCount`) are mutually exclusive. When `true`, LMT computes tested bits from `dwell_actual * ((rate + 1) / 64) * link_speed`.
- **BER confidence level (Poisson)**: For `N = 2^(samples/3)` bits and at most `E` errors, the confidence level that true BER is below `BER_target` is `CL = 1 - sum_{k=0}^{E} (lambda^k * exp(-lambda) / k!)` with `lambda = N * BER_target`.

