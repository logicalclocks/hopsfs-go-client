package hdfs

import (
	"bytes"
	"io"
	"path"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const inBlocks = 100 * 1024 // more than HopsFS stores in its database

// openTestDir makes a directory under /_test and removes it at the end.
func openTestDir(t *testing.T) (*Client, string) {
	client := getClient(t)
	dir := path.Join("/_test", "test-"+strconv.FormatInt(time.Now().UnixNano(), 10))
	require.NoError(t, client.MkdirAll(dir, 0755))
	t.Cleanup(func() { assert.NoError(t, client.RemoveAll(dir)) })
	return client, dir
}

func content(t *testing.T, c *Client, name string) []byte {
	f, err := c.Open(name)
	require.NoError(t, err)
	defer f.Close()
	b, err := io.ReadAll(f)
	require.NoError(t, err)
	return b
}

// A log is renamed while its writer is open, and the next log is made and kept open too. Each writer
// writes and closes its own file.
func TestAWriterKeepsItsFileWhenTheNameIsAnothers(t *testing.T) {
	for _, size := range []int{100, inBlocks} {
		for _, written := range []string{"before the rename", "after it"} {
			t.Run(strconv.Itoa(size)+" bytes "+written, func(t *testing.T) {
				c, dir := openTestDir(t)
				log, rotated := path.Join(dir, "log"), path.Join(dir, "log.1")
				first, second := bytes.Repeat([]byte("1"), size), bytes.Repeat([]byte("2"), size)
				write := func(w *FileWriter, b []byte) {
					_, err := w.Write(b)
					require.NoError(t, err)
				}

				a, err := c.CreateFile(log, 1, 128<<20, 0644, false, false)
				require.NoError(t, err)
				if written == "before the rename" {
					write(a, first)
				}
				require.NoError(t, c.Rename2(log, rotated, RENAME_NOREPLACE))
				b, err := c.CreateFile(log, 1, 128<<20, 0644, false, false)
				require.NoError(t, err)
				if written == "after it" {
					write(a, first)
				}
				assert.NoError(t, a.Close())
				write(b, second)
				assert.NoError(t, b.Close())
				assert.True(t, bytes.Equal(first, content(t, c, rotated)), "log.1 holds the first log")
				assert.True(t, bytes.Equal(second, content(t, c, log)), "log holds the second one")
				for w, name := range map[*FileWriter]string{a: rotated, b: log} {
					info, err := c.Stat(name)
					require.NoError(t, err)
					assert.Equal(t, info.(*FileInfo).FileId(), w.FileId(), name)
				}
			})
		}
	}
}

// The file of a writer is deleted and another one is made under its name: the close fails, and leaves
// the other one alone.
func TestTheCloseOfADeletedFileLeavesTheNextOne(t *testing.T) {
	for _, size := range []int{100, inBlocks} {
		t.Run(strconv.Itoa(size)+" bytes", func(t *testing.T) {
			c, dir := openTestDir(t)
			name := path.Join(dir, "f")
			a, err := c.CreateFile(name, 1, 128<<20, 0644, false, false)
			require.NoError(t, err)
			_, err = a.Write(bytes.Repeat([]byte("1"), size))
			require.NoError(t, err)
			require.NoError(t, c.Remove(name))
			b, err := c.CreateFile(name, 1, 128<<20, 0644, false, false)
			require.NoError(t, err)

			assert.Error(t, a.Close())
			info, err := c.Stat(name)
			require.NoError(t, err)
			assert.Zero(t, info.Size(), "nobody has written the next file yet")
			_, err = b.Write([]byte("second"))
			require.NoError(t, err)
			assert.NoError(t, b.Close())
			assert.Equal(t, "second", string(content(t, c, name)))
		})
	}
}
