# FINDINGS

Known defects that are not fixed yet. The change that fixes one removes it from
this list. The next free ID is F-007.

| ID | Location | Summary | Severity | Status |
| --- | --- | --- | --- | --- |
| F-006 | `pkg/flake/flake_internal_test.go`, `TestFlakeFor10Sec` | The test can fail under the race detector | LOW | Open |

## Details

### F-006: TestFlakeFor10Sec can fail under the race detector

The test needs one goroutine to use all 64 sequence numbers of a time unit.
With `-race` its loop, which also decomposes and checks each ID, reached 57 to
59 in four runs of four; without it the test passes. The generator is not at
fault. Fix: take the IDs of a time unit without checks in between, or keep the
assertion of the maximum to runs without the race detector.
