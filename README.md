# Space Defender backend

Run `./scripts/test-server.sh` from a checkout with Docker, Bash and curl. It checks Go formatting, runs vet and all Go package tests, builds the server image and starts it on an available loopback port. A successful request to `GET /healthz` returns HTTP 204. The script removes the test container on exit.

GitHub Actions runs this same check on pushes, pull requests and merge queues. Merging a PR pushes the resulting commit to the base branch, which starts a fresh test server for that commit. The test server lives only for the duration of the job. GitHub's repository setting automatically deletes eligible merged PR branches. On plans with private branch protection, require the `Docker test server` status check on `main` before merging. The check runs independently of this repository setting.

The health endpoint is the first backend entry point. Extend the same container smoke test with a Room ID round trip when the multiplayer service lands.
