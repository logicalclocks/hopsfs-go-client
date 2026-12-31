package hdfs

import (
	"os"
	"path"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// openTestDir makes a directory on the namenode NAMENODE_ADDRESS names, or on
// the ambient one, and removes it at the end.
func openTestDir(t *testing.T) (*Client, string) {
	base, client := "/_test", (*Client)(nil)
	if addr := os.Getenv("NAMENODE_ADDRESS"); addr != "" {
		var err error
		client, err = NewClient(ClientOptions{
			Addresses:         []string{addr},
			User:              os.Getenv("HADOOP_USER_NAME"),
			TLS:               os.Getenv("HOPSFS_TLS_CA") != "",
			RootCABundle:      os.Getenv("HOPSFS_TLS_CA"),
			ClientCertificate: os.Getenv("HOPSFS_TLS_CERT"),
			ClientKey:         os.Getenv("HOPSFS_TLS_KEY"),
		})
		require.NoError(t, err)
		t.Cleanup(func() { client.Close() })
		base = os.Getenv("HOPSFS_TEST_DIR")
	} else {
		client = getClient(t)
	}
	dir := path.Join(base, "test-"+strconv.FormatInt(time.Now().UnixNano(), 10))
	require.NoError(t, client.MkdirAll(dir, 0755))
	t.Cleanup(func() { assert.NoError(t, client.RemoveAll(dir)) })
	return client, dir
}

const inBlocks = 100 * 1024 // more than HopsFS stores in its database
