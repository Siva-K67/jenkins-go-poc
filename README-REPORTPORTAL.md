# Live test status in ReportPortal (experiment)

This page explains an experiment: showing the status of each Go test **live**, while a Jenkins build is still running, in a tool called ReportPortal. It has a short summary first, then the full setup steps.

Prepared on 2026-11-29. The main project page is [README.md](README.md).

---

## 1. Summary

**The goal.** While a Jenkins job runs Go tests, we want to see each test as it runs: running, passed, failed, skipped.

**What we have today.** A small Go tool (`cmd/live-status`) reads the Jenkins console log every 2 seconds and finds the test lines with a regex. It works, but it does not scale well:

- Jenkins gets one request per running build, every 2 seconds. More builds means more load.
- It depends on the text format of the log.
- It keeps no history.

**What we tried.** We run the tests with `go test -json` (Go's own machine-readable output) and **push** every test result to ReportPortal while the tests run. Jenkins is not polled.

**Result so far.**

| Question | Answer | How we know |
|---|---|---|
| Does ReportPortal show tests live, one by one? | Yes | We watched the running count grow while a run was replayed slowly |
| Does it show subtests, durations and test logs? | Subtests and durations yes. Logs: not checked yet | Seen on screen |
| Does it cost money? | No. ReportPortal is Apache-2.0 and the Go tool (goRP) is MIT | Checked on GitHub |
| Is it easy to run? | **No.** About 8 containers. Docs say at least 2 CPUs, 6 GB RAM and 20 GB disk for local use. A small production server is 4 CPUs, 8 GB RAM and 300 GB disk | ReportPortal hardware docs |
| Does it work from Jenkins? | **Not tested yet.** This page is the plan for that test | - |

**Problems found, and what we did.**

| Problem | What we did |
|---|---|
| The official Go tool (goRP) leaves skipped tests "running" forever | We wrote our own small reporter, `cmd/rp-report`, which reports them as skipped |
| goRP always ends the launch as "Passed", even if a test failed (read in its code) | `rp-report` ends it as "Failed" when a test failed. Unit tested, not yet seen on the real server |
| The ReportPortal page does not refresh by itself | Reload the page (Ctrl+R). Not fixed |
| The reporter needs Go 1.25, our Jenkins build container uses Go 1.23 | Use the `golang:1.25` image in the Jenkinsfile |

**What we need to decide.**

1. Run the Jenkins test described below (about 30 minutes) to see live results from a real Jenkins build.
2. Decide if the cost of running ReportPortal (a proper server and someone to look after it) is acceptable. If not, the lighter choice is the current tool plus a worker pool (`live-status -all`), which already exists.

---

## 2. How it works

```
Jenkins build  ->  go test -json  ->  rp-report  ->  ReportPortal  ->  web page
(golang:1.25)      (one event per      (our small      (stores it,       (you watch
                    test, live)         Go program)     keeps history)    it here)
```

Why each step:

- **`go test -json`**: Go prints one JSON line when a test starts and one when it ends. Go's docs say this stream is made for live reading.
- **`rp-report`**: reads those lines and sends each test to ReportPortal at once. It also fixes the two goRP gaps above. It never stops the tests if ReportPortal is down; it only prints a warning.
- **ReportPortal**: stores the results, so there is history, and shows them in a web page.

The normal test text is still printed in the Jenkins console, so the console stays readable and the old `live-status` tool still works.

---

## 3. What was tested, and what was not

**Tested** (inside a `golang:1.25` container, 2026-11-29):

- The image has Go 1.25.14, and `GOTOOLCHAIN` is `local`. So the `golang:1.23` image cannot build `rp-report`. The 1.25 image is needed.
- The build container reaches ReportPortal at `http://host.docker.internal:8090` (HTTP 200).
- `rp-report` builds there.
- `gotestsum` can make `results.xml` from a saved `results.json` (`--raw-command`).
- `rp-report` with missing settings stops with exit code 2 and a clear message.
- 23 unit tests for `rp-report` pass.
- Live display: seen on a slowly replayed run in Git Bash.
- The new Jenkinsfile steps were run by hand in a `golang:1.25` container with Jenkins-like settings (`WORKSPACE`, `BUILD_NUMBER`, the same bash script) and a **fake** API key: 29 tests ran, 3 were skipped, `results.json` was written, and `results.xml` was made from it. With the fake key, the console shows `rp-report: warning: start launch: status code error: 401` and the build still passes. A missing key stops the step with exit code 2.

**Not tested** (no Jenkins login was available to the author):

- The Jenkinsfile changes below, in the real Jenkins.
- A real send from Jenkins to ReportPortal with an API key.
- A launch ending as `FAILED` on the real server.
- A build that Jenkins aborts (see section 7).
- Many builds at once.

---

## 4. Setup

### Part 1. Start everything (PowerShell)

1. Start **Docker Desktop**, and wait until it says it is running. Jenkins and ReportPortal start by themselves after Docker starts.

2. Check the containers:

```powershell
docker ps
```

3. Check ReportPortal. Wait up to 2 minutes until it prints `200`:

```powershell
curl.exe -s -o NUL -w "%{http_code}" http://localhost:8090/api/health
```

If it never gets there, start it:

```powershell
docker compose -p reportportal -f "$HOME\reportportal-test\docker-compose.yml" start
```

4. Start the sample To-Do server. The tests call it. Leave this window open:

```powershell
cd C:\Users\Smart\Work\jenkins-go-poc
```

```powershell
go run ./cmd/todo-server
```

If ReportPortal was never installed on this machine, see section 8.

### Part 2. ReportPortal login and API key (browser)

1. Open http://localhost:8090
2. Log in with `admin@reportportal.internal` and the password `erebus`. This is the default password in the compose file. The old logins `superadmin` and `default` do **not** work in this version.
3. Click your user box (bottom left), then **Profile**, then the **API Keys** tab, then **Generate API Key**. Give it a name, for example `jenkins`.
4. **Copy the key right away.** It is shown only once. If you lose it, make a new one.
5. The project name is `superadmin_personal` (top left of the page).

Why: the reporter needs the key to log in, and the project name to know where to put the results.

### Part 3. Put the key into Jenkins (browser)

1. Open Jenkins at http://localhost:8080.
2. Go to **Manage Jenkins**, then **Credentials**, then the global domain, then **Add Credentials**. The words on your screen may be a little different.
3. Set **Kind** to `Secret text`, **Secret** to the API key, and **ID** to exactly `reportportal-api-key`.
4. Save.

Why: the key stays out of Git, and Jenkins hides it in the log.

### Part 4. Change the Jenkinsfile

These changes are **already made** in the `Jenkinsfile` of this repo. They are listed here so you can see what changed and why. If you set up a different Jenkinsfile, make the same five changes there.

**Change 1: use Go 1.25.** The reporter needs it.

```groovy
agent {
    docker { image 'golang:1.25' }
}
```

**Change 2: more time.** The first build also downloads and builds the reporter.

```groovy
options {
    timeout(time: 5, unit: 'MINUTES')
}
```

**Change 3: add two lines to the `environment` block.**

```groovy
RP_HOST    = 'http://host.docker.internal:8090'
RP_PROJECT = 'superadmin_personal'
```

Keep this existing line as it is. Do **not** set it to `"true"`, because that makes every build hang for 5 minutes in `TestSimulatedHang`:

```groovy
AIP_SIMULATE_HANG = "${params.SIMULATE_HANG}"
```

**Change 4: replace the whole `stage('Test')` with this.**

```groovy
stage('Test') {
    steps {
        sh 'rm -f results.json results.xml rp-report'
        sh 'go version'
        sh 'go install gotest.tools/gotestsum@v1.12.3'
        sh '(cd cmd/rp-report && go build -buildvcs=false -o "$WORKSPACE/rp-report" .)'
        withCredentials([string(credentialsId: 'reportportal-api-key', variable: 'GORP_API_KEY')]) {
            sh '''#!/bin/bash
set -eo pipefail
go test -json -count=1 ./... | tee results.json | "$WORKSPACE/rp-report" -host "$RP_HOST" -project "$RP_PROJECT" -launch "go-test-poc #$BUILD_NUMBER" -attr "build:$BUILD_NUMBER"
'''
        }
    }
}
```

Why each part:

- `rm -f results.json results.xml rp-report` runs first. The Jenkins workspace keeps its files between builds, so without it a build that fails early would publish the old results of an earlier build.
- `go build -buildvcs=false`: without it, the build failed in Jenkins with `error obtaining VCS status: exit status 128`. Go asks git for the commit, and git refuses (`dubious ownership`) because the workspace belongs to another user than the Go container. The reporter does not need the git stamp.
- `tee results.json` keeps a copy of the events for the archive step.
- `set -eo pipefail` makes the build fail if `go test` fails. The `#!/bin/bash` line selects the shell, but it does not keep Jenkins's normal `-e`, so we turn it on ourselves.
- The key comes from the Jenkins credential, never from the file.

**Change 5: in `post { always { ... } }`, add this as the first line.**

```groovy
sh '$GOPATH/bin/gotestsum --raw-command --junitfile results.xml -- cat results.json || true'
```

Why: `results.xml` used to be made by the old test step. Now it is made from the saved JSON.

### Part 5. Push to Git (PowerShell)

Jenkins reads the `Jenkinsfile` from this repo's Git, branch `main` (see section 4.2 of [README.md](README.md)). It must see the Jenkinsfile change **and** the `cmd/rp-report` folder, because the build compiles it. Both are already pushed to `main`. Run the commands below only if you change something yourself.

```powershell
cd C:\Users\Smart\Work\jenkins-go-poc
```

```powershell
git add Jenkinsfile cmd/rp-report cmd/live-status README.md README-REPORTPORTAL.md .gitignore
```

```powershell
git commit -m "Send live test results to ReportPortal"
```

```powershell
git push
```

Do not add `out.json`. It is a leftover test file.

### Part 6. Run and watch

1. In one browser tab, open http://localhost:8090 and log in. Click **Automated Launches** (the rocket icon in the left menu). Keep this tab visible, next to the Jenkins tab.
2. In another tab, open Jenkins at http://localhost:8080 and click **go-test-poc**.
3. Click **Build with Parameters**. Keep `INSTANCE_URL` as `http://host.docker.internal:8081`, leave `SIMULATE_HANG` unticked, and click **Build**. (`host.docker.internal` means your own computer, as seen from inside the Go container. `localhost` would mean the container itself.)
4. In the **Builds** list on the left, click the new build number at the top, then click **Console Output**. The first run is slower, because it downloads and builds the reporter before the tests start. You will see `go version`, then `go install`, then the test lines (`=== RUN`, `--- PASS`).
5. As soon as the first `=== RUN` line appears, go to the ReportPortal tab and press **Ctrl+R** every 3 seconds. Do not use the Refresh button inside the page.
6. Click the launch named `go-test-poc #<build number>` and keep pressing **Ctrl+R**. A normal run takes about 20 seconds (each test request waits 2 seconds on purpose, `stepDelay` in `aip_test.go`), so there is time to watch.
7. When the build ends (`Finished: SUCCESS`), look at the launch once more. Check that all tests are finished, and that the launch is passed.

If the new `Jenkinsfile` did not start (for example the build still runs the old steps), check that Part 5 (the push) was done to the `main` branch.

### What you should see

- The launch appears while the build is still running.
- Tests appear one by one. A test shows three dots while it runs, and a time (like `2s`) when it is done.
- The skipped tests show as skipped, not running.
- At the end the launch is passed, or failed if a test failed. The "failed" part was only unit tested.

### Part 7. Stop when you are done (PowerShell)

```powershell
docker compose -p reportportal -f "$HOME\reportportal-test\docker-compose.yml" stop
```

Then close the To-Do server window with Ctrl+C.

---

## 5. Problems and fixes

| Problem | Fix |
|---|---|
| Docker is not running | Start Docker Desktop first |
| Health check is not `200` | Wait 2 minutes, or run the `start` command in Part 1 |
| `rp-report: missing settings` | The credential ID is not exactly `reportportal-api-key`, or `RP_HOST` or `RP_PROJECT` is missing in the Jenkinsfile |
| `rp-report: warning: start launch: status code error: 401` (also `403`) | The API key is wrong or was deleted. Make a new key and update the Jenkins credential. The build still passes, but nothing reaches ReportPortal |
| `error obtaining VCS status: exit status 128` when building the reporter | Add `-buildvcs=false` to the `go build` line (already done in the Jenkinsfile). Cause: git refuses the workspace folder (`dubious ownership`) |
| The console shows `DONE 21 tests` right after a failed build | Old `results.json` from an earlier build. The `rm -f` step at the start of the Test stage removes it |
| Jenkins says the step `withCredentials` is unknown | Install the **Credentials Binding** plugin (Manage Jenkins, then Plugins) |
| An error about the project, or `start launch` | The project name is wrong. Use `superadmin_personal` |
| All tests fail with `connection refused` | The To-Do server (Part 1, step 4) is not running |
| The build is aborted after the timeout | Check that `AIP_SIMULATE_HANG` is `"${params.SIMULATE_HANG}"` |
| The page does not change | Press Ctrl+R in the browser |
| Everything shows "at once" when you test by hand | Do not test the pipe in Windows PowerShell 5.1. It holds back lines. Use Git Bash. Jenkins uses bash, so it is fine there |

---

## 6. Options we checked

| Option | Live per test for Go? | Result |
|---|---|---|
| Current tool: Jenkins console log + regex | Yes | Works, but polling load grows with builds. A worker pool (`live-status -all`) caps the load |
| **ReportPortal + `rp-report`** (this page) | Yes | Works live. Heavy to run |
| Own push service (reporter, Go service, Postgres, live page) | Yes | Best long-term design, most work. Not built |
| Jenkins JUnit plugin | No | Publishes results after the step ends |
| Jenkins JUnit Realtime Test Reporter | Not for Go here | It scans a JUnit XML file while tests run, but `gotestsum` writes that file only at the end of the run |
| Stage View, Blue Ocean, Log Parser | No | Stages only, deprecated, and log-line sorting |
| Allure (Jenkins plugin, Go adapters) | No | Report after the run |
| Allure TestOps, Datadog Test Optimization | Not confirmed for Go | Paid. Datadog starts at $20 per committer per month, billed yearly |
| GoTestWeb, gofutz, tgo and similar | Single machine only | Developer tools. GoTestWeb has had no update since 2022 |
| OpenTelemetry (go-test-trace, Leeway) | Not confirmed | Test timeline, not a pass or fail list |

---

## 7. Known gaps

- If Jenkins **aborts** the build (timeout or the stop button), `rp-report` is killed and cannot finish the launch. It stays "in progress" in ReportPortal until someone stops it by hand. This is from reading the code, not from a run. A fix is possible: finish the launch when the tool is told to stop.
- The ReportPortal page does not refresh by itself.
- Not tested: many builds at once, and running ReportPortal for a long time (backups, updates, users).
- Builds that start and finish between two looks at the Jenkins builds list are missed by `live-status -all`. This is about the old tool, not about ReportPortal.

---

## 8. First-time ReportPortal install (only if it is not on the machine yet)

ReportPortal runs from the official Docker Compose file. On this machine it lives in `C:\Users\Smart\reportportal-test\`, with the web page on port **8090**, because Jenkins already uses 8080. In the compose file, the web port was changed from `8080:8080` to `8090:8080`, and the dashboard port from `8081:8081` to `8091:8081`, because the sample To-Do server uses 8081.

```powershell
mkdir $HOME\reportportal-test
```

```powershell
curl.exe -L -o $HOME\reportportal-test\docker-compose.yml https://raw.githubusercontent.com/reportportal/reportportal/master/docker-compose.yml
```

Then change the two ports in that file as described above, and start it:

```powershell
docker compose -p reportportal -f "$HOME\reportportal-test\docker-compose.yml" up -d
```

Run `up -d` only **once**. Two runs at the same time clash on container names.

---

## 9. Sources

- ReportPortal: [hardware requirements](https://reportportal.io/docs/installation-steps/HardwareRequirements/), [installation guide](https://reportportal.io/installation/), [license on GitHub](https://github.com/reportportal/reportportal) (Apache-2.0)
- [goRP, the official Go tool](https://pkg.go.dev/github.com/reportportal/goRP) (MIT)
- [Go `test2json` documentation](https://pkg.go.dev/cmd/test2json)
- Jenkins: [JUnit step](https://www.jenkins.io/doc/pipeline/steps/junit/), [JUnit Realtime Test Reporter](https://www.jenkins.io/doc/pipeline/steps/junit-realtime-test-reporter/), [Blue Ocean](https://www.jenkins.io/doc/book/blueocean/), [`sh` step and shell choice](https://www.jenkins.io/doc/pipeline/steps/workflow-durable-task-step/)
- [Datadog Test Optimization for Go](https://docs.datadoghq.com/tests/setup/go/) and [pricing](https://www.datadoghq.com/pricing/list/)
- [Allure TestOps and Jenkins](https://docs.qameta.io/allure-testops/integrations/jenkins/)
