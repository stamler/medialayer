# Patched copy of github.com/rclone/Proton-API-Bridge v1.0.5

go.mod replaces the module with this folder. Only `file_upload.go` differs
from v1.0.5 (plus `upload_blocks_test.go`); `testcase/` and the upstream
tests, which need a Proton account, are left out.

The patch: when one block of an upload failed, the blocks still in flight
waited forever to report their result and never gave back their place in
the 20-place block upload semaphore. After a few failed uploads no block
could start, so every upload, and MediaLayer's sync lock renewal with
them, hung until the lock lapsed.

The same bug has an open upstream fix,
https://github.com/rclone/Proton-API-Bridge/pull/8 (it waits for every
block; this copy cancels the rest at the first error). Remove this folder
and the replace line once a release with that fix is out.

This folder is its own module, so the root `go test ./...` skips it. Run
its tests with `cd third_party/proton-api-bridge && GOFLAGS=-mod=mod go test .`
