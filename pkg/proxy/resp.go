package proxy

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// RESPType represents the type of RESP response
type RESPType byte

const (
	SimpleString   RESPType = '+'
	Error          RESPType = '-'
	Integer        RESPType = ':'
	BulkString     RESPType = '$'
	Array          RESPType = '*'
	Null           RESPType = '_'
	Boolean        RESPType = '#'
	Double         RESPType = ','
	BigNumber      RESPType = '('
	BlobError      RESPType = '!'
	VerbatimString RESPType = '='
	Map            RESPType = '%'
	Set            RESPType = '~'
	Push           RESPType = '>'
	Attribute      RESPType = '|'
)

// RESPValue represents a parsed RESP2/RESP3 value. Array holds aggregate members;
// maps and attributes use alternating keys and values. RESP3 scalar text is kept
// in Str to preserve double precision, big numbers and verbatim format tags.
type RESPValue struct {
	Type       RESPType
	Str        string
	Int        int64
	Array      []RESPValue
	Null       bool
	Attributes []RESPValue
}

// RESPReader wraps a bufio.Reader for parsing RESP protocol
type RESPReader struct {
	reader *bufio.Reader
}

// NewRESPReader creates a new RESP reader
func NewRESPReader(r io.Reader) *RESPReader {
	return &RESPReader{
		reader: bufio.NewReader(r),
	}
}

// Buffered returns the number of bytes already read from the connection but not yet parsed.
func (r *RESPReader) Buffered() int { return r.reader.Buffered() }

// ReadValue reads and parses a single RESP value
func (r *RESPReader) ReadValue() (*RESPValue, error) {
	typeByte, err := r.reader.ReadByte()
	if err != nil {
		return nil, err
	}

	switch RESPType(typeByte) {
	case SimpleString:
		return r.readSimpleString()
	case Error:
		return r.readError()
	case Integer:
		return r.readInteger()
	case BulkString:
		return r.readBulkString()
	case BlobError, VerbatimString:
		return r.readBlob(RESPType(typeByte))
	case Attribute:
		attributes, err := r.readAggregate(Attribute)
		if err != nil {
			return nil, err
		}
		value, err := r.ReadValue()
		if err != nil {
			return nil, err
		}
		value.Attributes = append([]RESPValue{*attributes}, value.Attributes...)
		return value, nil
	case Array, Map, Set, Push:
		return r.readAggregate(RESPType(typeByte))
	case Null, Boolean, Double, BigNumber:
		line, err := r.readLine()
		if err != nil {
			return nil, err
		}
		switch RESPType(typeByte) {
		case Null:
			if line != "" {
				return nil, fmt.Errorf("invalid RESP3 null")
			}
		case Boolean:
			if line != "t" && line != "f" {
				return nil, fmt.Errorf("invalid RESP3 boolean")
			}
		case Double:
			if _, err := strconv.ParseFloat(line, 64); err != nil {
				return nil, fmt.Errorf("invalid RESP3 double: %s", line)
			}
		case BigNumber:
			digits := line
			if strings.HasPrefix(digits, "-") || strings.HasPrefix(digits, "+") {
				digits = digits[1:]
			}
			if digits == "" || strings.IndexFunc(digits, func(c rune) bool { return c < '0' || c > '9' }) >= 0 {
				return nil, fmt.Errorf("invalid RESP3 big number")
			}
		}
		return &RESPValue{Type: RESPType(typeByte), Str: line}, nil
	default:
		return nil, fmt.Errorf("unknown RESP type: %c", typeByte)
	}
}

// readSimpleString reads a simple string (+OK\r\n)
func (r *RESPReader) readSimpleString() (*RESPValue, error) {
	line, err := r.readLine()
	if err != nil {
		return nil, err
	}
	return &RESPValue{Type: SimpleString, Str: line}, nil
}

// readError reads an error (-ERR message\r\n or -MOVED slot ip:port\r\n)
func (r *RESPReader) readError() (*RESPValue, error) {
	line, err := r.readLine()
	if err != nil {
		return nil, err
	}
	return &RESPValue{Type: Error, Str: line}, nil
}

// readInteger reads an integer (:1000\r\n)
func (r *RESPReader) readInteger() (*RESPValue, error) {
	line, err := r.readLine()
	if err != nil {
		return nil, err
	}
	num, err := strconv.ParseInt(line, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid integer: %s", line)
	}
	return &RESPValue{Type: Integer, Int: num}, nil
}

// readBulkString reads a bulk string ($6\r\nfoobar\r\n)
func (r *RESPReader) readBulkString() (*RESPValue, error) {
	return r.readBlob(BulkString)
}

func (r *RESPReader) readBlob(kind RESPType) (*RESPValue, error) {
	line, err := r.readLine()
	if err != nil {
		return nil, err
	}

	if line == "?" && kind == BulkString {
		return r.readStreamedString()
	}
	size, err := strconv.Atoi(line)
	if err != nil {
		return nil, fmt.Errorf("invalid bulk string size: %s", line)
	}

	// Handle null bulk string ($-1\r\n)
	if size == -1 && kind == BulkString {
		return &RESPValue{Type: BulkString, Null: true}, nil
	}
	if size < 0 || size > int(^uint(0)>>1)-2 {
		return nil, fmt.Errorf("invalid blob size: %s", line)
	}

	// Read the string data plus \r\n
	buf := make([]byte, size+2)
	if _, err := io.ReadFull(r.reader, buf); err != nil {
		return nil, err
	}

	// Verify \r\n terminator
	if buf[size] != '\r' || buf[size+1] != '\n' {
		return nil, fmt.Errorf("invalid bulk string terminator")
	}

	if kind == VerbatimString && (size < 4 || buf[3] != ':') {
		return nil, fmt.Errorf("invalid verbatim string format")
	}
	return &RESPValue{Type: kind, Str: string(buf[:size])}, nil
}

// Streamed strings and aggregates are normalized to their fixed-length forms.
func (r *RESPReader) readStreamedString() (*RESPValue, error) {
	var data bytes.Buffer
	for {
		marker, err := r.reader.ReadByte()
		if err != nil {
			return nil, err
		}
		if marker != ';' {
			return nil, fmt.Errorf("invalid streamed string chunk")
		}
		line, err := r.readLine()
		if err != nil {
			return nil, err
		}
		size, err := strconv.Atoi(line)
		if err != nil || size < 0 || size > int(^uint(0)>>1)-2 {
			return nil, fmt.Errorf("invalid chunk size")
		}
		if size == 0 {
			return &RESPValue{Type: BulkString, Str: data.String()}, nil
		}
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(r.reader, buf); err != nil {
			return nil, err
		}
		if buf[size] != '\r' || buf[size+1] != '\n' {
			return nil, fmt.Errorf("invalid chunk terminator")
		}
		data.Write(buf[:size])
	}
}

func (r *RESPReader) readAggregate(kind RESPType) (*RESPValue, error) {
	line, err := r.readLine()
	if err != nil {
		return nil, err
	}

	streamed := line == "?"
	count := 0
	if !streamed {
		count, err = strconv.Atoi(line)
	}
	if err != nil {
		return nil, fmt.Errorf("invalid array count: %s", line)
	}

	// Handle null array (*-1\r\n)
	if count == -1 && kind == Array {
		return &RESPValue{Type: Array, Null: true}, nil
	}
	if count < 0 {
		return nil, fmt.Errorf("invalid aggregate count")
	}
	if kind == Map || kind == Attribute {
		if count > int(^uint(0)>>1)/2 {
			return nil, fmt.Errorf("aggregate count overflow")
		}
		count *= 2
	}

	arr := make([]RESPValue, 0)
	for i := 0; streamed || i < count; i++ {
		if streamed {
			marker, err := r.reader.Peek(1)
			if err != nil {
				return nil, err
			}
			if marker[0] == '.' {
				line, err := r.readLine()
				if err != nil {
					return nil, err
				}
				if line != "." {
					return nil, fmt.Errorf("invalid aggregate terminator")
				}
				if (kind == Map || kind == Attribute) && len(arr)%2 != 0 {
					return nil, fmt.Errorf("unpaired map key")
				}
				break
			}
		}
		val, err := r.ReadValue()
		if err != nil {
			return nil, err
		}
		arr = append(arr, *val)
	}

	return &RESPValue{Type: kind, Array: arr}, nil
}

// readLine reads a line until \r\n
func (r *RESPReader) readLine() (string, error) {
	line, err := r.reader.ReadString('\n')
	if err != nil {
		return "", err
	}
	// Remove \r\n
	if len(line) < 2 || line[len(line)-2] != '\r' {
		return "", fmt.Errorf("invalid line terminator")
	}
	return line[:len(line)-2], nil
}

// Serialize converts a RESPValue back to wire format
func (v *RESPValue) Serialize() []byte {
	var buf bytes.Buffer
	for i := range v.Attributes {
		buf.Write(v.Attributes[i].Serialize())
	}

	switch v.Type {
	case SimpleString:
		buf.WriteByte('+')
		buf.WriteString(v.Str)
		buf.WriteString("\r\n")

	case Error:
		buf.WriteByte('-')
		buf.WriteString(v.Str)
		buf.WriteString("\r\n")

	case Integer:
		buf.WriteByte(':')
		buf.WriteString(strconv.FormatInt(v.Int, 10))
		buf.WriteString("\r\n")

	case Null, Boolean, Double, BigNumber:
		buf.WriteByte(byte(v.Type))
		buf.WriteString(v.Str)
		buf.WriteString("\r\n")

	case BlobError, VerbatimString:
		buf.WriteByte(byte(v.Type))
		buf.WriteString(strconv.Itoa(len(v.Str)))
		buf.WriteString("\r\n")
		buf.WriteString(v.Str)
		buf.WriteString("\r\n")

	case BulkString:
		buf.WriteByte('$')
		if v.Null {
			buf.WriteString("-1\r\n")
		} else {
			buf.WriteString(strconv.Itoa(len(v.Str)))
			buf.WriteString("\r\n")
			buf.WriteString(v.Str)
			buf.WriteString("\r\n")
		}

	case Array, Map, Set, Push, Attribute:
		buf.WriteByte(byte(v.Type))
		if v.Null {
			buf.WriteString("-1\r\n")
		} else {
			count := len(v.Array)
			if v.Type == Map || v.Type == Attribute {
				count /= 2
			}
			buf.WriteString(strconv.Itoa(count))
			buf.WriteString("\r\n")
			for _, elem := range v.Array {
				buf.Write(elem.Serialize())
			}
		}
	}

	return buf.Bytes()
}

// IsRedirectError checks if this is a MOVED or ASK error
// MOVED indicates the key is permanently on a different node
// ASK indicates the key is being migrated and should be queried on a different node
func (v *RESPValue) IsRedirectError() bool {
	if v.Type != Error && v.Type != BlobError {
		return false
	}
	return strings.HasPrefix(v.Str, "MOVED ") || strings.HasPrefix(v.Str, "ASK ")
}

// RewriteRedirectError rewrites a MOVED or ASK error to use a different address
// Both MOVED and ASK redirects need to be rewritten to point to local proxy endpoints
// Input format: "MOVED 3999 10.128.0.5:6379" or "ASK 3999 10.128.0.5:6379"
// Output format: "MOVED 3999 127.0.0.1:6381" or "ASK 3999 127.0.0.1:6381"
// Note: ASKING is a command sent by clients, not a response, so it doesn't need rewriting
func (v *RESPValue) RewriteRedirectError(nodeMap map[string]string) bool {
	if !v.IsRedirectError() {
		return false
	}

	// Parse the error message
	parts := strings.Fields(v.Str)
	if len(parts) != 3 {
		return false
	}

	redirectType := parts[0] // "MOVED" or "ASK"
	slot := parts[1]         // slot number
	targetAddr := parts[2]   // "ip:port"

	// Look up the local address for this remote address
	localAddr, found := nodeMap[targetAddr]
	if !found {
		return false
	}

	// Rewrite the error message with local address
	// This ensures clients are redirected to the proxy instead of cluster nodes directly
	v.Str = fmt.Sprintf("%s %s %s", redirectType, slot, localAddr)
	return true
}

// RewriteClusterSlots rewrites CLUSTER SLOTS response to replace cluster node IPs/ports with local addresses
// CLUSTER SLOTS format: array of [start_slot, end_slot, master_node_array, replica1_array, ...]
// Node array format: [ip_bulk_string, port_integer, node_id_bulk_string]
func (v *RESPValue) RewriteClusterSlots(nodeMap map[string]string) bool {
	if v.Type != Array || v.Null {
		return false
	}
	before := v.Serialize()
	if err := rewriteTopology(v, nodeMap); err != nil {
		*v = RESPValue{Type: Error, Str: "TRYAGAIN proxy topology is refreshing"}
		return false
	}
	return !bytes.Equal(before, v.Serialize())
}
