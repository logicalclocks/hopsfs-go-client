// Package transfer implements wire transfer with the datanodes.
package transfer

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strconv"

	hdfs "github.com/colinmarc/hdfs/v2/internal/protocol/hadoop_hdfs"
	"google.golang.org/protobuf/proto"
)

const (
	dataTransferVersion = 0x1c
	writeBlockOp        = 0x50
	readBlockOp         = 0x51
	checksumBlockOp     = 0x55
)

var errInvalidResponse = errors.New("invalid response from datanode")

// maxPrefixedMessageLength bounds the varint-prefixed messages read from a
// DataNode: SASL handshake replies, op responses and pipeline acks.
const maxPrefixedMessageLength = 1 << 20

func makePrefixedMessage(msg proto.Message) ([]byte, error) {
	msgBytes, err := proto.Marshal(msg)
	if err != nil {
		return nil, err
	}

	lengthBytes := make([]byte, binary.MaxVarintLen32)
	n := binary.PutUvarint(lengthBytes, uint64(len(msgBytes)))
	return append(lengthBytes[:n], msgBytes...), nil
}

func readPrefixedMessage(r io.Reader, msg proto.Message) error {
	varintBytes := make([]byte, binary.MaxVarintLen32)
	n, err := io.ReadAtLeast(r, varintBytes, binary.MaxVarintLen32)
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	} else if err != nil {
		return err
	}

	respLength, varintLength := binary.Uvarint(varintBytes)
	if respLength > maxPrefixedMessageLength {
		return fmt.Errorf("%w: message of %d bytes exceeds the %d byte limit", errInvalidResponse, respLength, maxPrefixedMessageLength)
	}

	// The latter case happens if the datanode sent us an empty message, and
	// it we read too many bytes from the conn (i.e., we read bytes from the
	// next message). Since we can't put them back in the pipe, this is
	// irreperable. We could avoid this by reading one byte at a time until we
	// have a varint, but in practice this shouldn't happen anyway.
	if varintLength < 1 || varintLength+int(respLength) < n {
		return errInvalidResponse
	}

	// We may have grabbed too many bytes when reading the varint.
	respBytes := make([]byte, respLength)
	extraLength := copy(respBytes, varintBytes[varintLength:])
	_, err = io.ReadFull(r, respBytes[extraLength:])
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	} else if err != nil {
		return err
	}

	return proto.Unmarshal(respBytes, msg)
}

// A op request to a datanode:
// +-----------------------------------------------------------+
// |  Data Transfer Protocol Version, int16                    |
// +-----------------------------------------------------------+
// |  Op code, 1 byte                                          |
// +-----------------------------------------------------------+
// |  varint length + OpReadBlockProto                         |
// +-----------------------------------------------------------+
func writeBlockOpRequest(w io.Writer, op uint8, msg proto.Message) error {
	header := []byte{0x00, dataTransferVersion, op}
	msgBytes, err := makePrefixedMessage(msg)
	if err != nil {
		return err
	}

	req := append(header, msgBytes...)
	_, err = w.Write(req)
	if err != nil {
		return err
	}

	return nil
}

// The initial response from a datanode, in the case of reads and writes:
// +-----------------------------------------------------------+
// |  varint length + BlockOpResponseProto                     |
// +-----------------------------------------------------------+
func readBlockOpResponse(r io.Reader) (*hdfs.BlockOpResponseProto, error) {
	resp := &hdfs.BlockOpResponseProto{}
	err := readPrefixedMessage(r, resp)

	return resp, err
}

const HOPSFS_CLOUD_DATANODE_HOSTNAME_OVERRIDE_ENV = "HOPSFS_CLOUD_DATANODE_HOSTNAME_OVERRIDE"
const HOPSFS_CLOUD_DATANODE_PORT_OVERRIDE_ENV = "HOPSFS_CLOUD_DATANODE_PORT_OVERRIDE"

// getDatanodeAddress returns the address to dial for a DataNode. With remote
// access it is the external address the DataNode publishes, and the overrides
// are ignored. Otherwise it is the in-cluster address, with the host and port
// replaced by the override variables when they are set.
func getDatanodeAddress(datanode *hdfs.DatanodeIDProto, useHostname, remoteAccess bool) (string, error) {
	if remoteAccess {
		host := datanode.GetExternalHostName()
		port := datanode.GetExternalXferPort()
		if host == "" || port == 0 {
			return "", fmt.Errorf("remote access is enabled but the namenode did not publish an external datanode address (datanode %s)",
				datanode.GetDatanodeUuid())
		}
		return fmt.Sprintf("%s:%d", host, port), nil
	}

	var host string
	if useHostname {
		host = datanode.GetHostName()
	} else {
		host = datanode.GetIpAddr()
	}
	port := datanode.GetXferPort()

	if hostOverride := getEnv(HOPSFS_CLOUD_DATANODE_HOSTNAME_OVERRIDE_ENV); hostOverride != "" {
		host = hostOverride
	}
	if portOverride := getEnv(HOPSFS_CLOUD_DATANODE_PORT_OVERRIDE_ENV); portOverride != "" {
		i, err := strconv.ParseUint(portOverride, 10, 16)
		if err != nil {
			return "", fmt.Errorf("bad override port %s=%s", HOPSFS_CLOUD_DATANODE_PORT_OVERRIDE_ENV, portOverride)
		}
		port = uint32(i)
	}

	return fmt.Sprintf("%s:%d", host, port), nil
}
