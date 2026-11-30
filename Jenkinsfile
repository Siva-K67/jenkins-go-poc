pipeline {
    agent {
        // CHANGED (ReportPortal): was golang:1.23. The reporter in cmd/rp-report needs Go 1.25,
        // and the golang image does not download a newer Go by itself (GOTOOLCHAIN=local).
        docker { image 'golang:1.25' }
    }

    // ADDED: stop a stuck build. Jenkins aborts it after 5 minutes (a normal run takes about 20 seconds,
    // and the first build also downloads and builds the ReportPortal reporter). Was 2 minutes.
    options {
        timeout(time: 5, unit: 'MINUTES')
    }

    // ADDED: an input that the caller can send when starting the job
    parameters {
        string(
            name: 'INSTANCE_URL',
            defaultValue: 'http://host.docker.internal:8081',
            description: 'Base URL of the server to test'
        )
        // ADDED (PoC): more inputs, to test how several fields and a secret travel
        string(name: 'ENVIRONMENT', defaultValue: '', description: 'Optional: environment name')
        string(name: 'CLIENT_ID', defaultValue: '', description: 'Optional: client id')
        password(name: 'CLIENT_SECRET', defaultValue: '', description: 'Optional: client secret (PoC: test value only)')
        string(name: 'INPUT_JSON', defaultValue: '', description: 'Optional: the whole input as one JSON string')
        // ADDED (PoC): makes one test sleep, to simulate a stuck build
        booleanParam(name: 'SIMULATE_HANG', defaultValue: false, description: 'PoC: simulate a stuck build')
    }

    environment {
        HOME    = "${WORKSPACE}"
        GOCACHE = "${WORKSPACE}/.cache/go-build"
        GOPATH  = "${WORKSPACE}/.gopath"
        // ADDED: pass the input to the Go tests as an env var
        AIP_INSTANCE_URL = "${params.INSTANCE_URL}"
        // ADDED (PoC): the extra inputs, also as env vars
        AIP_ENVIRONMENT   = "${params.ENVIRONMENT}"
        AIP_CLIENT_ID     = "${params.CLIENT_ID}"
        AIP_CLIENT_SECRET = "${params.CLIENT_SECRET}"
        AIP_INPUT_JSON    = "${params.INPUT_JSON}"
        AIP_SIMULATE_HANG = "${params.SIMULATE_HANG}"
        // ADDED (ReportPortal): where to send the live test results, and into which project.
        // host.docker.internal means your own computer, as seen from inside the Go container.
        RP_HOST    = 'http://host.docker.internal:8090'
        RP_PROJECT = 'superadmin_personal'
    }

    stages {
        // ADDED: stop early if the URL is empty, and print it
        stage('Check input') {
            steps {
                script {
                    if (!params.INSTANCE_URL?.trim()) {
                        error('INSTANCE_URL is empty')
                    }
                }
                sh 'echo "Testing against: $AIP_INSTANCE_URL"'
            }
        }
        stage('Test') {
            steps {
                // CHANGED (ReportPortal): the workspace keeps its files between builds. Remove the old
                // reports first, so a build that fails early can never publish the results of an older build.
                sh 'rm -f results.json results.xml rp-report'
                sh 'go version'
                // ADDED: install gotestsum into the workspace. It is used after the run, to make results.xml.
                // Kept at v1.12.3 (tested with Go 1.25 too).
                sh 'go install gotest.tools/gotestsum@v1.12.3'
                // CHANGED (ReportPortal): build the reporter. It is a separate Go module (cmd/rp-report),
                // so `go test ./...` does not include it.
                // -buildvcs=false: go build asks git for the commit, and git refuses with "dubious ownership"
                // because the workspace belongs to another user than the Go container (exit status 128).
                // The reporter does not need the git stamp.
                sh '(cd cmd/rp-report && go build -buildvcs=false -o "$WORKSPACE/rp-report" .)'
                // CHANGED (ReportPortal): run the tests as JSON events and send each test to ReportPortal
                // while the tests are still running.
                // - tee results.json keeps a copy of the events for the archive step.
                // - The shebang below picks bash, but it does not keep Jenkins' normal -e, so we turn on
                //   -e and pipefail ourselves. Then the build fails if go test fails.
                // - -count=1 turns off Go's test cache, so tests really run (and hit the server) every build.
                // - Do NOT add -v: go test -json already prints the "=== RUN" and "--- PASS" lines in the
                //   console (rp-report prints them), and an extra -v makes Go hold back subtest results.
                // - The API key comes from the Jenkins credential "reportportal-api-key" (secret text).
                withCredentials([string(credentialsId: 'reportportal-api-key', variable: 'GORP_API_KEY')]) {
                    sh '''#!/bin/bash
set -eo pipefail
go test -json -count=1 ./... | tee results.json | "$WORKSPACE/rp-report" -host "$RP_HOST" -project "$RP_PROJECT" -launch "go-test-poc #$BUILD_NUMBER" -attr "build:$BUILD_NUMBER"
'''
                }
            }
        }
    }

    post {
        // ADDED: always publish reports, even when tests fail
        always {
            // CHANGED (ReportPortal): results.xml used to come from gotestsum during the run.
            // Now it is made from the saved results.json. `|| true` so a missing file does not hide the real error.
            sh '$GOPATH/bin/gotestsum --raw-command --junitfile results.xml -- cat results.json || true'
            junit allowEmptyResults: true, testResults: 'results.xml'
            archiveArtifacts artifacts: 'results.json,results.xml', allowEmptyArchive: true
        }
        success { echo 'Tests passed' }
        failure { echo 'Tests failed - check the console output' }
    }
}