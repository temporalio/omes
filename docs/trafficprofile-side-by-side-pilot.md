# Trafficprofile side-by-side pilot

**Passed independent review.** Stock and spec ran from 23:19:26 to 23:39:26 PST on December 4, 2026. The measured window was minutes 10–20 at scale 0.001, seed 1, and real-time pacing. Each arm recorded 5,778 successful starts across the full pilot.

| Measured result | Stock | Spec | Spec vs. stock |
| --- | ---: | ---: | ---: |
| Starts | 2,890 | 2,889 | −0.035% |
| Persistence requests per start | 33.774 | 18.436 | −45.4% |
| Completed workflow tasks per start | 2.921 | 1.014 | −65.3% |
| Postgres rows written per start | 58.990 | 28.144 | −52.3% |
| Postgres `executions` updates per start | 8.746 | 3.057 | −65.0% |
| WAL bytes per start | 108,895 | 106,619 | −2.1% |
| Server CPU milliseconds per start | 42.22 | 29.40 | −30.4% |
| Eager activities | 2,996 | 0 | −100% |

First-start skew was 0.091 s. The reviewer confirmed matching schedules and worker settings, an unchanged shared dynamic config, and all ten workflow types in both visibility reports. All 120 sampled histories parsed. Spec recorded 47 eager activities during warmup and zero in the measured window. Both arms finished cleanup with zero running pilot workflows.

Neither arm recorded a successful Flora close. Each had 64 failed Orbit VM workflows and 3,136 running Flora workflows at the end of load. The stock and spec server builds differ in ancestry, Go version, and dependencies, so the results compare these pinned builds. The two databases grew by about 240 MiB together in the measured window, projecting to roughly 14.0 GiB over ten hours at the same rate.

[Run log](namespace-traffic-benchmark-log.md#side-by-side-stock--spec) · [Full comparison](../bench-out/side-by-side-0.001-20261204T231920/compare.md)
