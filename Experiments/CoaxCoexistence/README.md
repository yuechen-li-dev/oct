# B200mini coax coexistence experiment

**Result:** the two-radio design is useful as a sub-gigabit lab demonstrator,
not a path to 2.5 Gbps simultaneous payload. The protected spectrum case
delivered **117.504 Mbps per direction (235.008 Mbps aggregate)**. The model
compares channel-access policies; it does not qualify an RF installation.

## Reproduce

From the Oct checkout root, on Windows:

```powershell
go run ./cmd/oct version
go run ./cmd/oct build ./Experiments/CoaxCoexistence/coexistence.oct
& ./Experiments/CoaxCoexistence/coexistence.oct.exe
go run ./cmd/oct test ./Experiments/CoaxCoexistence --execution compiled
go run ./cmd/oct test ./Experiments/CoaxCoexistence --execution interpreted
```

`go run ./cmd/oct run ./Experiments/CoaxCoexistence/coexistence.oct` also
runs the same experiment in the interpreter. No external payload, sidecar,
hardware, or network is used. The CLI prints the link budget and a CSV block.
Each case uses seeds 1103, 4027, 9871, 13751, 45887, giving 100,000
one-millisecond slots per case. Incumbent and detector streams are forked
independently; policies for the same workload see matching traces.

## Design and radio budget

Use **scheduled frequency-division duplex (FDD) with an explicit allowlist**:
one carrier band for A→B and a disjoint one for B→A. Both can transmit in
the same slot. Protect the **entire configured incumbent spectrum** rather
than reclassifying quiet slices as free spectrum. The implemented allocator
takes a verified protected upper edge and selects the first eligible pair
from a bounded list of hypothetical filter bands, or mutes both directions.
The 1218 MHz scenario has model bands 1325–1349 and 1451–1475 MHz. The
assumed path ends at 1675 MHz; a 1794 MHz protected edge leaves no pair.
The assumed 80 MHz plant-edge guard and 100 MHz inter-lane guard are inputs
to the model, **not** sufficient-isolation specifications.

A hardware protocol would start muted and agree the pair and slot clock over
a trusted control path (e.g. Ethernet on a lab bench). Each radio would have
an appropriately filtered Tx and Rx path into the same coax, and would only
enable RF with a fresh agreed plan, peer readiness, and verified RF
isolation. It would mute on control loss, loss of timing, overload, or new
incumbent energy, and require revalidation before resuming. Energy sensing
would veto transmissions, never grant access to a protected band. That
control protocol, filter response, and RF kill latency are not implemented
or timed by this model.

- The B200mini is 1 Tx × 1 Rx with up to 56 MHz instantaneous RF bandwidth,
  up to 61.44 MS/s and 12-bit converters. Ettus documents a shared host
  budget of 61.44 MS/s for 16-bit I/Q over USB, not 61.44 MS/s of guaranteed
  continuous streaming **each way**. The modeled 30 MS/s per stream spends
  60 MS/s of that budget per radio; host performance is untested.
  At that published shared throughput, the I/Q wire budget itself is
  61.44 million × 32 bits = 1.96608 Gbps aggregate. Packing each sample
  into fewer bits may fit more samples in that budget, not more I/Q wire
  bits. This is a bound for the documented host-streaming envelope, not
  a bound for a hypothetical custom FPGA modem.
- Each lane uses 24 MHz occupied bandwidth, 256-QAM (8 bits per
  symbol), 0.80 FEC rate, 0.85 OFDM/framing efficiency and 0.90 data duty
  cycle, for 117.504 Mbps each way assuming a clean lane can sustain 256-QAM.
  This is simulated link payload, not measured TCP/Ethernet throughput.
- Even 56 MHz × 12 bits per symbol (uncoded 4096-QAM, no overhead) gives
  672 Mbps each way, or 1.344 Gbps in sum. This is an illustrative
  modulation ceiling, not a universal RF bound. The stock digital
  12+12-bit RX I/Q stream at 61.44 MS/s can encode no more than
  1.47456 Gbps of information **per direction** before overhead; that
  bound alone does not rule out 2.5 Gbps aggregate.
- The ideal AWGN Shannon calculation at 56 MHz per direction needs
  67.194 dB SNR for 1.25 Gbps each way (2.5 Gbps in sum), or 134.388 dB
  for 2.5 Gbps each way. Real filter, converter, linearity, and cancellation
  limits make the former an impractical operating point as well. At the
  modeled 256-QAM efficiency, reaching those two targets requires about
  255 and 511 MHz **per direction**, respectively, before guard bands.
- Illustrative residual leakage check, not an RF calibration: for 0 dBm
  local TX, −50 dBm desired RX and −92 dBm noise in the victim receiver
  band, effective isolation of 70/85/100 dB gives 19.973/34.210/41.361 dB
  SINR when powers are added in linear units. This does not include
  blocking, compression, clock errors, notches, or distortion.

## Incumbent model and results

This is an **8 p.m. stress proxy, not an Xfinity trace**. Peak subscriber
traffic does not define the RF channel map. Treat a downstream channel as a
continuous broadcast even if it has no user packets for this apartment.
For overlapping burst allocations, consider two independent synthetic
incumbent lanes. Each 100 µs tick has busy-to-idle probability 0.08 and
idle-to-busy probability 0.20 or 0.32, giving 71.43% or 80% stationary
occupancy. These probabilities are illustrative, not fitted to Comcast, and
the model does not reproduce DOCSIS MAP grants, minislots, or FDX coordination.

The first tick is sensing/control and the following nine carry one packet
per enabled direction; any co-channel overlap loses that packet. LBT is a
generous two-end clear-channel assessment baseline, not a full CSMA/CA
implementation: it assumes timely exchange of both decisions, independent
1% false-busy and 10% miss probabilities per sensor, plus a 5% common
blind spot on busy slots that forces both to miss. The ideal-sense variant
uses perfect knowledge **only at the sensing tick**. The oracle has
impossible lookahead and transmits only if all nine data ticks are idle; it
bounds collision-free throughput for this **fixed packet/slot** geometry.
For example, its per-lane quiet-window probability in stationarity is
`P(idle) × (1 − p_start)^8`, cross-checked by an Oct test.

| Case | Aggregate Mbps | Attempted packets overlapping incumbent |
|---|---:|---:|
| 1218 MHz profile / protected FDD | 235.008 | 0% |
| 1794 MHz profile / protected FDD | 0 | No attempts |
| Unverified plan / protected FDD | 0 | No attempts |
| Continuous downstream / two-end LBT | 0 | 100% |
| Continuous downstream / perfect instant sense | 0 | No attempts |
| 71% bursty / two-end LBT | 8.792 | 88.394% |
| 71% bursty / perfect instant sense | 8.836 | 86.823% |
| 71% bursty / slot oracle | 11.068 | 0% |
| 80% bursty / two-end LBT | 1.508 | 97.378% |
| 80% bursty / perfect instant sense | 1.501 | 96.818% |
| 80% bursty / slot oracle | 2.223 | 0% |

The protected FDD result means **zero co-channel overlap by construction**,
not zero leakage into a cable modem. This is not a waveform, error-rate,
adjacent-channel-emissions, modem desense, USB sustained-rate, or measured
plant-throughput test. Shorter packets or different burst durations can
change the LBT numbers, but the SISO RF bandwidth limit remains.

## USRP X440 rerun

The same Oct entry point runs the X440 cases and prints a second results
table. The hardware configuration is two X440s with the `CG_1600` FPGA
image and 100 GbE streaming. Ettus validated simultaneous RX and TX at
1,000 MS/s per stream using DPDK. Each simulated endpoint uses one
transmit stream and one receive stream, or 32 Gbps per direction for
16-bit I and 16-bit Q samples before transport overhead.
At the selected sample rate, the usable baseband width is approximately
800 MHz per channel. The modeled 4 GS/s converter clock places every
selected band below the first Nyquist boundary at 2 GHz. [UHD X4x0 manual](https://files.ettus.com/manual/page_usrp_x4xx.html#x4xx_100gbe) ·
[Ettus sampling-rate and converter tables](https://kb.ettus.com/About_Sampling_Rates_and_Master_Clock_Rates_for_the_USRP_X440)

| X440 FDD case | Occupied MHz per direction | A → B and B → A, each | Aggregate payload | Co-channel overlap |
|---|---:|---:|---:|---:|
| Verified 1218 MHz, original allowlist | 24 | 117.504 Mbps | 235.008 Mbps | 0% |
| Verified 1218 MHz, entire remaining passband assumed usable | 138.5 | 678.096 Mbps | 1,356.192 Mbps | 0% |
| Verified 1794 MHz under the original 1675 MHz path limit | 0 | 0 | 0 | No attempts |
| Unverified plan | 0 | 0 | 0 | No attempts |
| Electrically isolated coax control | 600 | 2,937.600 Mbps | 5,875.200 Mbps | 0% |

The wide shared case keeps both original guard widths and gives the model
every frequency from 1298 to 1675 MHz. The 100 MHz inter-lane gap leaves
277 MHz for the occupied bands, giving 138.5 MHz each with symmetric FDD.
That places the lanes at 1298–1436.5 and 1536.5–1675 MHz. The result is an
upper bound for this FDD geometry and the assumed modulation. Additional
notches or a lower usable cable edge could reduce it. Even the same
budget with 4096-QAM gives only 1.017 Gbps each way. At 256-QAM the target
needs more than 510.6 MHz per direction and a cable upper edge above
2.419 GHz under the same guard geometry.

The isolated control keeps the 1675 MHz path limit and the 100 MHz FDD
gap. With the DOCSIS feed electrically absent, it uses 200–800 MHz and
900–1500 MHz. The 2.938 Gbps per direction assumes 256-QAM across the
occupied bandwidth, with the original 0.80 FEC rate, 0.85 OFDM/framing
efficiency and 0.90 data duty cycle. If the link only supports 64-QAM,
the same bands yield 2.203 Gbps per direction. NI publishes X440 256-QAM
EVM results at 100 MHz. The wider 600 MHz link estimate assumes adequate
EVM, filtering, and DSP capacity across both bands. Actual payload
throughput requires a simultaneous TX/RX test with the full modem.
[NI X440 transmitter and receiver specifications](https://www.ni.com/docs/en-US/bundle/ettus-usrp-x440-specs/page/specs.html)

For the overlapping-spectrum comparators, the program applies the same
synthetic traffic and detector decisions to two hypothetical 600 MHz
lanes. It assumes any overlap in a payload slot loses that packet, as in
the B200mini run. At 71% occupancy, two-end listen-before-talk attempted
transmissions that overlapped 88.394% of the time and yielded 219.791 Mbps
aggregate. The oracle reached 276.693 Mbps aggregate with zero overlaps.
At 80% occupancy those rates were 37.689 and 55.579 Mbps. The X440
calculation uses the original packet counts and scales the payload per
successful packet by the occupied width.

## Hardware boundary and sources

Do not transmit into coax that is still tied to the ISP or neighbors on
the strength of this simulation. Use an electrically isolated point-to-point
run with controlled attenuation, terminations, and suitable 50 Ω SDR to
75 Ω coax interfaces for bench work. Any coexistence validation needs
operator agreement, physical topology, actual plant allocations, filters,
emission measurements at victim ports, and modem error/MER monitoring.
A quiet point seen by these radios does not prove the absence of a hidden
incumbent receiver or provisioned spectrum elsewhere in the plant.

- [Ettus B200mini datasheet](https://kb.ettus.com/images/6/64/USRP_B200mini_Data_Sheet.pdf)
  and [Ettus host sample-rate limits](https://kb.ettus.com/About_USRP_Bandwidths_and_Sampling_Rates);
  the [UHD hardware manual](https://files.ettus.com/manual/page_usrp_b200.html) describes separate TRX/RX2 ports and input limits.
- [CableLabs DOCSIS 3.1 physical layer](https://account.cablelabs.com/server/alfresco/d2eb7f4e-5966-4023-99f5-6e44a812abca),
  [DOCSIS 4.0 physical layer](https://account.cablelabs.com/server/alfresco/fe65f5be-47ba-475b-8652-3dc0bf17aeea#page=48),
  and [continuous downstream vs. burst upstream](https://www.cablelabs.com/blog/docsis-4-0-interop-upstream-speed).
- [SCTE 235 coax coexistence guidance](https://mocalliance.org/access/SCTE-235-2017.pdf)
  covers MoCA 1.1/2.0 plus DOCSIS 3.1; it is precedent for preferring
  separation and measuring isolation, not approval of these bands or this design.
- [Actiontec EA-10](https://actiontec.com/broadband/) is an example of
  10 Gbps full-duplex Ethernet-over-coax specified for a dedicated
  point-to-point cable without splitters, not a shared-plant qualification.
