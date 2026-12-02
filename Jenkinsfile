// PR tests of hopsfs-go-client against a real HopsFS: RonDB, the HopsFS
// schema and hopsfs-standalone, brought up by hopsfs-standalone's
// ci/hopsfs-ci.sh on the agent hops-enterprise's test pipeline uses. GitHub
// starts this job through hopsfs-standalone's ci/jenkins-run.sh from
// .github/workflows/tests.yml and shows its result on the PR; the job and the
// runner are set up as hopsfs-standalone's ci/RUNNER.md describes.
pipeline {
    agent {
        node {
            label 'local'
        }
    }
    options {
        // One build at a time, so this job's fixed mysqld port and container
        // names never collide.
        disableConcurrentBuilds()
        timeout(time: 90, unit: 'MINUTES')
    }
    parameters {
        string(name: 'sha1', defaultValue: 'master', description: '''Required. What to build; pull request runs fill it in. Examples:
master: the latest commit on master.
origin/pr-merge/58: pull request 58 merged into master, what the pull request check builds.
origin/pr/58: the last commit of pull request 58, not merged.
8547899a98318bae911fcfdc2841a5eb2456fad3: one exact commit (full hash), which must be on master or in a pull request.''')
        string(name: 'PR_NUMBER', defaultValue: '', description: '''Optional. Only a label on the build: the pull request the run is for. Example: 58. Leave empty when building by hand.''')
    }
    environment {
        STANDALONE_REPO = 'https://github.com/smkniazi/hopsfs-standalone.git'
        STANDALONE_BRANCH = 'HOPSFS-473'
        STANDALONE_DIR = "${WORKSPACE}@hopsfs-standalone"
        HOPSFS_CI = "${WORKSPACE}@hopsfs-standalone/ci/hopsfs-ci.sh"
        HOPSFS_CI_SUFFIX = "ci_${env.JOB_BASE_NAME.replaceAll('[^a-zA-Z0-9]', '').toLowerCase()}"
        HOPSFS_CI_MYSQL_PORT = '19306'
        HOPSFS_CI_WORK = "${WORKSPACE}@hopsfs-ci"
        HOPSFS_CI_LOGS = "${WORKSPACE}/ci-logs"
        HOPSFS_CI_MAVEN_SETTINGS = credentials('HOPS_MAVEN_SETTINGS_FILE')
    }
    stages {
        stage('checkout hopsfs-standalone') {
            steps {
                dir("${STANDALONE_DIR}") {
                    git url: "${STANDALONE_REPO}", branch: "${STANDALONE_BRANCH}"
                }
            }
        }
        stage('clean') {
            steps {
                sh '"$HOPSFS_CI" clean'
            }
        }
        stage('rondb') {
            steps {
                sh '"$HOPSFS_CI" rondb'
            }
        }
        stage('build hopsfs-standalone') {
            steps {
                sh '"$HOPSFS_CI" build'
            }
        }
        stage('schema') {
            steps {
                sshagent(['id_rsa']) {
                    sh '"$HOPSFS_CI" schema'
                }
            }
        }
        stage('start hopsfs') {
            steps {
                sh '"$HOPSFS_CI" start'
            }
        }
        stage('test') {
            steps {
                sh '"$HOPSFS_CI" test golang:1.26-bookworm ci/tests.sh'
            }
        }
    }
    post {
        always {
            sh '"$HOPSFS_CI" down'
            archiveArtifacts(artifacts: 'ci-logs/**', allowEmptyArchive: true, fingerprint: false)
        }
    }
}
