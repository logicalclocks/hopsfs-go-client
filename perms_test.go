package hdfs

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChmod(t *testing.T) {
	client := getClient(t)

	touch(t, "/_test/tochmod")

	err := client.Chmod("/_test/tochmod", 0777)
	require.NoError(t, err)

	fi, err := client.Stat("/_test/tochmod")
	assert.NoError(t, err)
	assert.EqualValues(t, 0777, fi.Mode())
}

func TestChmodDir(t *testing.T) {
	client := getClient(t)

	mkdirp(t, "/_test/dirtochmod")

	err := client.Chmod("/_test/dirtochmod", 0777)
	require.NoError(t, err)

	fi, err := client.Stat("/_test/dirtochmod")
	assert.NoError(t, err)
	assert.EqualValues(t, 0777|os.ModeDir, fi.Mode())
}

func TestChmodNonexistent(t *testing.T) {
	t.Skip()
	client := getClient(t)

	baleet(t, "/_test/nonexistent")

	err := client.Chmod("/_test/nonexistent", 0777)
	assertPathError(t, err, "chmod", "/_test/nonexistent", os.ErrNotExist)
}

func TestChmodWithoutPermission(t *testing.T) {
	client2 := getClientForUser(t, "gohdfs2")

	mkdirp(t, "/_test/accessdenied")

	err := client2.Chmod("/_test/accessdenied", 0777)
	assertPathError(t, err, "chmod", "/_test/accessdenied", os.ErrPermission)
}

func TestCheckAccess(t *testing.T) {
	client := getClient(t)

	touchMask(t, "/_test/tocheckaccess", 0600)

	require.NoError(t, client.CheckAccess("/_test/tocheckaccess", 0o4))
	require.NoError(t, client.CheckAccess("/_test/tocheckaccess", 0o6))
}

func TestCheckAccessDir(t *testing.T) {
	client := getClient(t)

	mkdirpMask(t, "/_test/dirtocheckaccess", 0700)

	require.NoError(t, client.CheckAccess("/_test/dirtocheckaccess", 0o5))
}

func TestCheckAccessWithoutPermission(t *testing.T) {
	client2 := getClientForUser(t, "gohdfs2")

	touchMask(t, "/_test/tocheckaccessdenied", 0600)

	err := client2.CheckAccess("/_test/tocheckaccessdenied", 0o4)
	assertPathError(t, err, "check access", "/_test/tocheckaccessdenied", os.ErrPermission)
}

func TestCheckAccessAfterChmod(t *testing.T) {
	client := getClient(t)

	touchMask(t, "/_test/tocheckaccessrevoked", 0600)
	require.NoError(t, client.CheckAccess("/_test/tocheckaccessrevoked", 0o4))

	require.NoError(t, client.Chmod("/_test/tocheckaccessrevoked", 0200))

	err := client.CheckAccess("/_test/tocheckaccessrevoked", 0o4)
	assertPathError(t, err, "check access", "/_test/tocheckaccessrevoked", os.ErrPermission)
}

func TestCheckAccessNonexistent(t *testing.T) {
	client := getClient(t)

	baleet(t, "/_test/nonexistent")

	err := client.CheckAccess("/_test/nonexistent", 0o4)
	assertPathError(t, err, "check access", "/_test/nonexistent", os.ErrNotExist)
}

// A client with no namenode connection panics on any call that reaches the
// namenode, so an ErrInvalid here was returned before the RPC.
func TestCheckAccessInvalidMode(t *testing.T) {
	client := &Client{}

	for _, mode := range []os.FileMode{0o10, os.ModeDir | 0o4} {
		err := client.CheckAccess("/_test/nonexistent", mode)
		assertPathError(t, err, "check access", "/_test/nonexistent", os.ErrInvalid)
	}
}

func TestChown(t *testing.T) {
	superClient := getClientForSuperUser(t)

	touch(t, "/_test/tochown")

	err := superClient.Chown("/_test/tochown", "foo", "bar")
	require.NoError(t, err)

	fi, err := superClient.Stat("/_test/tochown")
	assert.NoError(t, err)
	assert.EqualValues(t, fi.(*FileInfo).Owner(), "foo")
	assert.EqualValues(t, fi.(*FileInfo).OwnerGroup(), "bar")
}

func TestChownDir(t *testing.T) {
	superClient := getClientForSuperUser(t)

	mkdirp(t, "/_test/tochowndir")

	err := superClient.Chown("/_test/tochowndir", "foo", "bar")
	require.NoError(t, err)

	fi, err := superClient.Stat("/_test/tochowndir")
	assert.NoError(t, err)
	assert.EqualValues(t, fi.(*FileInfo).Owner(), "foo")
	assert.EqualValues(t, fi.(*FileInfo).OwnerGroup(), "bar")
}

func TestChownNonexistent(t *testing.T) {
	superClient := getClientForSuperUser(t)

	baleet(t, "/_test/nonexistent")

	err := superClient.Chown("/_test/nonexistent", "gohdfs2", "")
	assertPathError(t, err, "chown", "/_test/nonexistent", os.ErrNotExist)
}

func TestChownWithoutPermission(t *testing.T) {
	client2 := getClientForUser(t, "gohdfs2")

	mkdirp(t, "/_test/accessdenied")

	err := client2.Chown("/_test/accessdenied", "owner", "")
	assertPathError(t, err, "chown", "/_test/accessdenied", os.ErrPermission)
}

func TestChtimes(t *testing.T) {
	client := getClient(t)

	touch(t, "/_test/tochtime")

	birthday := time.Date(1990, 1, 22, 14, 33, 35, 0, time.UTC)
	client.Chtimes("/_test/tochtime", birthday, birthday)

	fi, err := client.Stat("/_test/tochtime")
	assert.NoError(t, err)
	assert.EqualValues(t, birthday, fi.ModTime().UTC(), birthday)
	assert.EqualValues(t, birthday, fi.(*FileInfo).AccessTime().UTC(), birthday)
}
