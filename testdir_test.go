package hdfs

import (
	"path"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// openTestDir makes a directory under /_test and removes it at the end.
func openTestDir(t *testing.T) (*Client, string) {
	client := getClient(t)
	dir := path.Join("/_test", "test-"+strconv.FormatInt(time.Now().UnixNano(), 10))
	require.NoError(t, client.MkdirAll(dir, 0755))
	t.Cleanup(func() { assert.NoError(t, client.RemoveAll(dir)) })
	return client, dir
}

const inBlocks = 100 * 1024 // more than HopsFS stores in its database
