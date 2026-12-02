#!/bin/bash
# tests.sh
#
# Runs the hopsfs-go-client tests, Go and bats, inside the container that
# hopsfs-standalone's ci/hopsfs-ci.sh test starts next to a running HopsFS
# standalone (see the Jenkinsfile). That container sets HADOOP_CONF_DIR,
# HADOOP_NAMENODE and HOPSFS_STANDALONE_JAR, and runs this as root, which the
# standalone takes as its superuser, as the old Apache CI's runner user was.

set -euo pipefail

apt-get update -qq
apt-get install -y -qq --no-install-recommends default-jre-headless bats >/dev/null

# The copied checkout belongs to the Jenkins user, not root; without this git
# refuses it, and the Makefile's git describe and go's VCS stamping fail.
git config --global --add safe.directory '*'

# Hadoop's FsShell from the standalone jar stands in for the `hadoop fs` the
# bats tests shell out to (cmd/hdfs/test/helper.bash).
export HADOOP_FS="java -cp $HADOOP_CONF_DIR:$HOPSFS_STANDALONE_JAR org.apache.hadoop.fs.FsShell"

# The .pb.go files are checked in; touching them keeps make from
# regenerating them with protoc.
find . -name '*.pb.go' -exec touch {} +
make

# A file written through FsShell must read back through the hdfs CLI: proves
# the client config, the jar and the DataNode path before the suite runs.
echo hopsfs-ci > /tmp/smoke.txt
$HADOOP_FS -put -f /tmp/smoke.txt /_test/ci-smoke.txt
[ "$(./hdfs cat /_test/ci-smoke.txt)" = "hopsfs-ci" ] || { echo "smoke check: read back differs" >&2; exit 1; }
$HADOOP_FS -rm -skipTrash /_test/ci-smoke.txt

go test -v -race -count=1 -p 1 -timeout 30m ./...
bats ./cmd/hdfs/test/*.bats
