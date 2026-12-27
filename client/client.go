// Package client talks to a Tessera server over TCP.
//
//	c, err := client.Connect("localhost:7432")
//	res, err := c.Query("SELECT * FROM users")
//
// Values come back as Go types chosen from the column's SQL type: INTEGER
// becomes int64, FLOAT float64, BOOLEAN bool, TIMESTAMP and DATE time.Time,
// BLOB []byte, TEXT string, and NULL nil.
package client

import (
	"bufio"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/Jason-Muxin-Han/tessera"
	"github.com/Jason-Muxin-Han/tessera/internal/wire"
)

// Client is a connection to a Tessera server.
type Client struct {
	conn net.Conn
	r    *bufio.Reader
}

// Connect dials a server.
func Connect(addr string) (*Client, error) {
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		return nil, err
	}
	return &Client{conn: conn, r: bufio.NewReaderSize(conn, 64<<10)}, nil
}

// Close closes the connection.
func (c *Client) Close() error {
	wire.WriteFrame(c.conn, []byte{wire.KindQuit})
	return c.conn.Close()
}

// Query runs one or more statements and returns the result of the last one
// that produced rows.
func (c *Client) Query(sql string) (*tessera.Result, error) {
	if err := wire.WriteFrame(c.conn, wire.EncodeQuery(sql)); err != nil {
		return nil, err
	}
	var res tessera.Result
	var cols []wire.Column
	var firstErr error
	for {
		payload, err := wire.ReadFrame(c.r)
		if err != nil {
			return nil, err
		}
		if len(payload) == 0 {
			return nil, errors.New("client: empty frame")
		}
		switch payload[0] {
		case wire.KindRowDescription:
			if cols, err = wire.DecodeRowDescription(payload); err != nil {
				return nil, err
			}
			res.Columns = res.Columns[:0]
			for _, col := range cols {
				res.Columns = append(res.Columns, tessera.Column{Name: col.Name, Type: col.Type})
			}
		case wire.KindDataRow:
			values, err := wire.DecodeDataRow(payload)
			if err != nil {
				return nil, err
			}
			row := make([]any, len(values))
			for i, v := range values {
				typ := ""
				if i < len(cols) {
					typ = cols[i].Type
				}
				row[i] = decode(v, typ)
			}
			res.Rows = append(res.Rows, row)
		case wire.KindCommand:
			_, text, err := wire.DecodeText(payload)
			if err != nil {
				return nil, err
			}
			res.Tag = text
			res.RowsAffected = affectedFromTag(text)
		case wire.KindError:
			_, text, err := wire.DecodeText(payload)
			if err != nil {
				return nil, err
			}
			if firstErr == nil {
				firstErr = errors.New(text)
			}
		case wire.KindReady:
			if firstErr != nil {
				return nil, firstErr
			}
			return &res, nil
		default:
			return nil, fmt.Errorf("client: unexpected frame kind %q", payload[0])
		}
	}
}

func affectedFromTag(tag string) int64 {
	fields := strings.Fields(tag)
	if len(fields) == 0 {
		return 0
	}
	n, err := strconv.ParseInt(fields[len(fields)-1], 10, 64)
	if err != nil {
		return 0
	}
	return n
}

func decode(v *string, typ string) any {
	if v == nil {
		return nil
	}
	switch strings.ToUpper(typ) {
	case "INTEGER":
		if n, err := strconv.ParseInt(*v, 10, 64); err == nil {
			return n
		}
	case "FLOAT":
		if f, err := strconv.ParseFloat(*v, 64); err == nil {
			return f
		}
	case "BOOLEAN":
		return *v == "true"
	case "TIMESTAMP":
		for _, layout := range []string{"2006-01-02 15:04:05.999999", "2006-01-02 15:04:05"} {
			if t, err := time.Parse(layout, *v); err == nil {
				return t.UTC()
			}
		}
	case "DATE":
		if t, err := time.Parse("2006-01-02", *v); err == nil {
			return t.UTC()
		}
	case "BLOB":
		if b, err := hex.DecodeString(*v); err == nil {
			return b
		}
	}
	return *v
}
