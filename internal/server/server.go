// Package server exposes a Tessera database over TCP using the wire protocol.
package server

import (
	"bufio"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"

	"github.com/Jason-Muxin-Han/tessera/internal/engine"
	"github.com/Jason-Muxin-Han/tessera/internal/wire"
)

// Server accepts connections and runs statements for them.
type Server struct {
	db     *engine.DB
	ln     net.Listener
	wg     sync.WaitGroup
	closed atomic.Bool
}

// Serve starts listening on addr.
func Serve(db *engine.DB, addr string) (*Server, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	s := &Server{db: db, ln: ln}
	s.wg.Add(1)
	go s.accept()
	return s, nil
}

// Addr returns the address the server listens on.
func (s *Server) Addr() string { return s.ln.Addr().String() }

// Close stops the server and waits for open connections to finish.
func (s *Server) Close() error {
	if s.closed.Swap(true) {
		return nil
	}
	err := s.ln.Close()
	s.wg.Wait()
	return err
}

func (s *Server) accept() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handle(conn)
		}()
	}
}

func (s *Server) handle(nc net.Conn) {
	defer nc.Close()
	c := s.db.Conn()
	defer c.Close()
	r := bufio.NewReaderSize(nc, 64<<10)
	w := bufio.NewWriterSize(nc, 64<<10)
	for {
		payload, err := wire.ReadFrame(r)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				wire.WriteFrame(w, wire.EncodeText(wire.KindError, err.Error()))
				w.Flush()
			}
			return
		}
		kind, text, err := wire.DecodeRequest(payload)
		if err != nil {
			wire.WriteFrame(w, wire.EncodeText(wire.KindError, err.Error()))
			wire.WriteFrame(w, wire.Ready)
			w.Flush()
			continue
		}
		if kind == wire.KindQuit {
			return
		}
		s.respond(w, c, text)
		if err := w.Flush(); err != nil {
			return
		}
	}
}

func (s *Server) respond(w *bufio.Writer, c *engine.Conn, sql string) {
	results, err := c.Exec(sql)
	if err != nil {
		wire.WriteFrame(w, wire.EncodeText(wire.KindError, err.Error()))
		wire.WriteFrame(w, wire.Ready)
		return
	}
	for _, res := range results {
		if len(res.Columns) > 0 {
			cols := make([]wire.Column, len(res.Columns))
			for i, col := range res.Columns {
				cols[i] = wire.Column{Name: col.Name, Type: col.Type.String()}
			}
			wire.WriteFrame(w, wire.EncodeRowDescription(cols))
			for _, row := range res.Rows {
				vals := make([]*string, len(row))
				for i, v := range row {
					if v.IsNull() {
						continue
					}
					text := v.Display()
					vals[i] = &text
				}
				wire.WriteFrame(w, wire.EncodeDataRow(vals))
			}
		}
		wire.WriteFrame(w, wire.EncodeText(wire.KindCommand, res.Tag))
	}
	wire.WriteFrame(w, wire.Ready)
}
