package hdfs

import (
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
)

// remoteError stands in for the namenode's answer, whose type the rpc package
// keeps to itself.
type remoteError struct {
	exception string
	message   string
}

func (e remoteError) Method() string    { return "getFileInfo" }
func (e remoteError) Desc() string      { return "ERROR_APPLICATION" }
func (e remoteError) Exception() string { return e.exception }
func (e remoteError) Message() string   { return e.message }
func (e remoteError) Error() string     { return e.message }

func TestInterpretExceptionSubtreeLockIsEBUSY(t *testing.T) {
	err := interpretException(remoteError{
		exception: "org.apache.hadoop.ipc.RetriableException",
		message:   "org.apache.hadoop.ipc.SubtreeLockedException: The subtree mlruns is locked by Namenode Id: 1. Active Namenodes are: [1]\n\tat io.hops.transaction.lock.INodeLock.checkSubtreeLock(INodeLock.java:278)",
	})
	assert.Equal(t, syscall.EBUSY, err)
}

func TestInterpretExceptionOtherRetriableExceptionIsReturnedAsIs(t *testing.T) {
	in := remoteError{exception: "org.apache.hadoop.ipc.RetriableException", message: "NameNode still not started"}
	assert.Equal(t, in, interpretException(in))
}

func TestInterpretExceptionNameRefusedByCollationIsInvalid(t *testing.T) {
	refusal := remoteError{javaIOException, "File/Dir name \"/dir/\u03b1.txt\" does not confrom latin1_general_cs collation.\n\tat org.apache.hadoop.hdfs.server.namenode.NameNodeRpcServer.checkCollation(NameNodeRpcServer.java:1628)"}
	assert.Equal(t, os.ErrInvalid, interpretException(refusal))

	typed := remoteError{illegalArgumentException, "File/Dir name \"/dir/\u03b1.txt\" does not conform to latin1_general_cs collation."}
	assert.Equal(t, os.ErrInvalid, interpretException(typed))

	// Another failure on a path that holds the phrase stays what it is.
	for _, message := range []string{
		"Cannot delete /dir/latin1_general_cs collation. Name node is in safe mode.",
		"File/Dir name \"/dir/latin1_general_cs collation.txt\" exceeds the length limit.",
	} {
		other := remoteError{javaIOException, message}
		assert.Equal(t, other, interpretException(other))
	}
}

// Against the namenode itself, which words the refusal.
func TestNameRefusedByCollation(t *testing.T) {
	client := getClient(t)
	mkdirp(t, "/_test/collation")
	touch(t, "/_test/collation/plain.txt")
	name := "/_test/collation/\u03b1.txt"

	_, err := client.Stat(name)
	assert.ErrorIs(t, err, os.ErrInvalid, "stat")
	assert.ErrorIs(t, client.Mkdir(name, 0755), os.ErrInvalid, "mkdir")
	_, err = client.Create(name)
	assert.ErrorIs(t, err, os.ErrInvalid, "create")
	assert.ErrorIs(t, client.Remove(name), os.ErrInvalid, "remove")
	assert.ErrorIs(t, client.Chmod(name, 0600), os.ErrInvalid, "chmod")
	_, err = client.SetReplication(name, 1)
	assert.ErrorIs(t, err, os.ErrInvalid, "setReplication")
	var pathErr *os.PathError
	if assert.ErrorAs(t, err, &pathErr) {
		assert.Equal(t, "setReplication", pathErr.Op)
	}
	assert.ErrorIs(t, client.Rename2(name, "/_test/collation/other.txt", RENAME_OPTION_NONE), os.ErrInvalid, "rename from")
	assert.ErrorIs(t, client.Rename("/_test/collation/plain.txt", name), os.ErrInvalid, "rename to")

	infos, err := client.ReadDir("/_test/collation")
	assert.NoError(t, err)
	if assert.Len(t, infos, 1) {
		assert.Equal(t, "plain.txt", infos[0].Name())
	}
}

// HopsFS wraps a namenode exception in an IOException whose message starts
// with the cause's class name.
func TestInterpretWrappedException(t *testing.T) {
	wrapped := func(cause string) error {
		return remoteError{javaIOException, cause + ": details\n\tat org.apache..."}
	}
	assert.Equal(t, os.ErrNotExist, interpretException(wrapped(fileNotFoundException)))
	assert.Equal(t, os.ErrExist, interpretException(wrapped(fileAlreadyExistsException)))
	assert.Equal(t, os.ErrNotExist, interpretException(remoteError{fileNotFoundException, "x"}))
}
