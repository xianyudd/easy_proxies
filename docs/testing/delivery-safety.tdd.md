# Delivery Safety Verification

The guarantees come from the delivery review: frontend development must not target the live management port by default, publishing must be deliberate, a clean image must include the React WebUI, and a bind-mounted rollout must prove activation or recovery without logging node URIs.

| Guarantee | Verification | Result |
| --- | --- | --- |
| Vite does not implicitly forward to the management port; only an explicit IPv4 loopback port other than 9091 is supported | `node --test web/tests/*.test.mjs` | Four new assertions failed on the old config. After the fix, all 19 frontend tests passed. |
| PR and publishing have different permissions and triggers; both use a candidate check; Docker builds from locked frontend sources | `python3 -B -m unittest scripts.tests.test_delivery_workflow` | Four policy tests failed against the old workflows and Dockerfile; all four passed after the changes. |
| Deploy from a verified binary without retagging; restart, version and smoke failures go through rollback; failed or interrupted recovery blocks a second rollout | `python3 -B -m unittest scripts.tests.test_deploy_main_container` | 18 cases passed with mock Podman, systemd and smoke commands. The capacity regression failed before the backup limit was implemented. Tests cover successful activation, verified rollback, failed rollback, interruption, concurrency and backup retention. |
| The candidate configuration starts with no external network and the actual Go binary serves both management JSON and the newly embedded React entry | A temporary source copy without `dist`, `pnpm build`, production-tagged `go build -mod=readonly`, and loopback requests in a private Linux network namespace | `/api/nodes` reported one synthetic node; `/` named the React bundle; the bundle request returned a nonempty JavaScript response. The first harness attempt exited during its wait loop; the corrected harness passed. |
| Both Go test profiles still pass | `go test -short -race -count=1 -p 2 ./...`; `CGO_ENABLED=0 go test -short -count=1 -p 2 -tags 'with_utls with_quic with_grpc with_wireguard with_gvisor with_clash_api' ./...` | Both passed using cached Go 1.26.10 and dependencies. |

ShellCheck for the deployment and candidate scripts, YAML parsing and `bash -n` for workflow run blocks, and `git diff --check` passed. Temporary test directories and the network namespace were scoped to their runs.

The isolated configuration regression also failed on the original default, then passed alongside the explicit fixture import test. These two tests run separately from the 22 Python workflow/deployment tests.

The mocked deployment tests do not exercise a real restart, live data restoration, or an operator's proxy verifier. The isolated binary run does not validate Docker Buildx, ARM64 emulation, GitHub scheduling or a registry push. The GitHub branch protection and production service were not changed. See [delivery and recovery](../delivery.md) for the operator procedure.
