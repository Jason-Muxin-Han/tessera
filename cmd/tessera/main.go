// Command tessera is the command line interface of the Tessera database.
//
//	tessera shell app.tessera          interactive SQL shell
//	tessera exec app.tessera "SELECT 1"
//	tessera serve app.tessera --addr :7432
//	tessera check app.tessera          consistency checker
//	tessera bench app.tessera          throughput benchmark
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/Jason-Muxin-Han/tessera"
	"github.com/Jason-Muxin-Han/tessera/internal/engine"
	"github.com/Jason-Muxin-Han/tessera/internal/server"
)

const version = "0.1.0"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}
	cmd := os.Args[1]
	args := os.Args[2:]
	var err error
	switch cmd {
	case "shell":
		err = shell(args)
	case "exec":
		err = execCmd(args)
	case "serve":
		err = serve(args)
	case "check":
		err = check(args)
	case "bench":
		err = bench(args)
	case "version", "--version", "-v":
		fmt.Println("tessera", version)
	case "help", "--help", "-h":
		usage()
	default:
		err = fmt.Errorf("unknown command %q", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `tessera `+version+`

usage:
  tessera shell <database>            interactive SQL shell
  tessera exec  <database> <sql>      run statements and print the result
  tessera serve <database> [--addr]   serve the database over TCP
  tessera check <database>            verify physical and logical consistency
  tessera bench <database> [--rows]   run a small throughput benchmark
  tessera version
`)
}

func openDB(path string) (*tessera.DB, error) {
	return tessera.Open(path, tessera.Options{Sync: true})
}

// ---- shell ----

func shell(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: tessera shell <database>")
	}
	db, err := openDB(args[0])
	if err != nil {
		return err
	}
	defer db.Close()
	conn := db.Conn()
	defer conn.Close()
	fmt.Printf("tessera %s — %s\nType .help for help, .quit to exit.\n", version, args[0])

	in := bufio.NewReader(os.Stdin)
	var buf strings.Builder
	for {
		if buf.Len() == 0 {
			fmt.Print("tessera> ")
		} else {
			fmt.Print("      -> ")
		}
		line, err := in.ReadString('\n')
		if err != nil && line == "" {
			fmt.Println()
			return nil
		}
		line = strings.TrimSpace(line)
		if buf.Len() == 0 && strings.HasPrefix(line, ".") {
			if done := dotCommand(conn, line); done {
				return nil
			}
			continue
		}
		buf.WriteString(line)
		buf.WriteString("\n")
		text := buf.String()
		if !strings.HasSuffix(strings.TrimSpace(text), ";") {
			if err == io.EOF {
				break
			}
			continue
		}
		buf.Reset()
		if strings.TrimSpace(text) == "" {
			continue
		}
		res, err := conn.Exec(text)
		if err != nil {
			fmt.Println("error:", err)
			continue
		}
		printResult(res)
		if err == io.EOF {
			return nil
		}
	}
	return nil
}

// dotCommand handles the shell's meta commands. It reports whether the shell
// should exit.
func dotCommand(conn *tessera.Conn, line string) bool {
	fields := strings.Fields(line)
	switch fields[0] {
	case ".quit", ".exit":
		return true
	case ".help":
		fmt.Println(`.tables            list tables and views
.schema <table>    show a table's columns
.indexes <table>   show a table's indexes
.quit              exit`)
	case ".tables":
		if res, err := conn.Query("SHOW TABLES"); err == nil {
			printResult(res)
		}
	case ".schema":
		if len(fields) < 2 {
			fmt.Println("usage: .schema <table>")
			return false
		}
		if res, err := conn.Query("SHOW COLUMNS FROM " + fields[1]); err == nil {
			printResult(res)
		} else {
			fmt.Println("error:", err)
		}
	case ".indexes":
		if len(fields) < 2 {
			fmt.Println("usage: .indexes <table>")
			return false
		}
		if res, err := conn.Query("SHOW INDEXES FROM " + fields[1]); err == nil {
			printResult(res)
		} else {
			fmt.Println("error:", err)
		}
	default:
		fmt.Printf("unknown command %s\n", fields[0])
	}
	return false
}

// ---- exec ----

func execCmd(args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: tessera exec <database> <sql>")
	}
	db, err := openDB(args[0])
	if err != nil {
		return err
	}
	defer db.Close()
	conn := db.Conn()
	defer conn.Close()
	res, err := conn.Exec(args[1])
	if err != nil {
		return err
	}
	printResult(res)
	return nil
}

// ---- serve ----

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	addr := fs.String("addr", ":7432", "address to listen on")
	if len(args) < 1 {
		return fmt.Errorf("usage: tessera serve <database> [--addr host:port]")
	}
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	db, err := engine.Open(args[0], engine.Options{Sync: true})
	if err != nil {
		return err
	}
	defer db.Close()
	srv, err := server.Serve(db, *addr)
	if err != nil {
		return err
	}
	fmt.Printf("tessera listening on %s\n", srv.Addr())
	// Block until the process is interrupted.
	select {}
}

// ---- check ----

func check(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: tessera check <database>")
	}
	db, err := tessera.Open(args[0], tessera.Options{})
	if err != nil {
		return err
	}
	defer db.Close()
	rep, err := db.Check()
	if err != nil {
		return err
	}
	fmt.Printf("pages: %d, tables: %d, row versions: %d (%d live), index entries: %d\n",
		rep.Pages, rep.Tables, rep.Versions, rep.LiveVersions, rep.IndexEntries)
	for _, w := range rep.Warnings {
		fmt.Println("warning:", w)
	}
	for _, e := range rep.Errors {
		fmt.Println("error:", e)
	}
	if len(rep.Errors) > 0 {
		return fmt.Errorf("%d consistency errors", len(rep.Errors))
	}
	fmt.Println("ok")
	return nil
}

// ---- bench ----

func bench(args []string) error {
	fs := flag.NewFlagSet("bench", flag.ContinueOnError)
	rows := fs.Int("rows", 50000, "rows to load")
	if len(args) < 1 {
		return fmt.Errorf("usage: tessera bench <database> [--rows n]")
	}
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	db, err := tessera.Open(args[0], tessera.Options{Sync: false})
	if err != nil {
		return err
	}
	defer db.Close()
	conn := db.Conn()
	defer conn.Close()
	if _, err := conn.Exec(`DROP TABLE IF EXISTS bench`); err != nil {
		return err
	}
	if _, err := conn.Exec(`CREATE TABLE bench (id INTEGER PRIMARY KEY, k INTEGER, v TEXT)`); err != nil {
		return err
	}
	if _, err := conn.Exec(`CREATE INDEX bench_k ON bench (k)`); err != nil {
		return err
	}

	n := *rows
	start := time.Now()
	if err := conn.Begin(); err != nil {
		return err
	}
	for i := 0; i < n; i++ {
		if _, err := conn.Exec(fmt.Sprintf(`INSERT INTO bench VALUES (%d, %d, 'value-%d')`, i, i%1000, i)); err != nil {
			return err
		}
	}
	if err := conn.Commit(); err != nil {
		return err
	}
	elapsed := time.Since(start)
	fmt.Printf("insert:  %8d rows in %8.3fs  (%9.0f rows/s)\n", n, elapsed.Seconds(), float64(n)/elapsed.Seconds())

	start = time.Now()
	for i := 0; i < n; i++ {
		if _, err := conn.Query(fmt.Sprintf(`SELECT v FROM bench WHERE id = %d`, (i*7919)%n)); err != nil {
			return err
		}
	}
	elapsed = time.Since(start)
	fmt.Printf("point:   %8d lookups in %8.3fs  (%9.0f rows/s)\n", n, elapsed.Seconds(), float64(n)/elapsed.Seconds())

	queries := n / 100
	start = time.Now()
	for i := 0; i < queries; i++ {
		if _, err := conn.Query(fmt.Sprintf(`SELECT count(*), sum(id) FROM bench WHERE k BETWEEN %d AND %d`, i%900, i%900+50)); err != nil {
			return err
		}
	}
	elapsed = time.Since(start)
	fmt.Printf("range:   %8d scans in %8.3fs  (%9.0f scans/s)\n", queries, elapsed.Seconds(), float64(queries)/elapsed.Seconds())

	start = time.Now()
	if err := conn.Begin(); err != nil {
		return err
	}
	for i := 0; i < n/10; i++ {
		if _, err := conn.Exec(fmt.Sprintf(`UPDATE bench SET v = 'updated' WHERE id = %d`, i*10)); err != nil {
			return err
		}
	}
	if err := conn.Commit(); err != nil {
		return err
	}
	elapsed = time.Since(start)
	fmt.Printf("update:  %8d rows in %8.3fs  (%9.0f rows/s)\n", n/10, elapsed.Seconds(), float64(n/10)/elapsed.Seconds())

	start = time.Now()
	if _, err := conn.Query(`SELECT k, count(*), sum(id), avg(id) FROM bench GROUP BY k`); err != nil {
		return err
	}
	fmt.Printf("group:   1000 groups over %d rows in %.3fs\n", n, time.Since(start).Seconds())
	return nil
}

// ---- output ----

func printResult(res *tessera.Result) {
	if res == nil {
		return
	}
	if len(res.Columns) == 0 {
		if res.Tag != "" {
			fmt.Println(res.Tag)
		}
		return
	}
	widths := make([]int, len(res.Columns))
	for i, c := range res.Columns {
		widths[i] = len(c.Name)
	}
	cells := make([][]string, len(res.Rows))
	for r, row := range res.Rows {
		cells[r] = make([]string, len(res.Columns))
		for c := range res.Columns {
			text := "NULL"
			if c < len(row) && row[c] != nil {
				text = fmt.Sprint(row[c])
			}
			cells[r][c] = text
			if len(text) > widths[c] {
				widths[c] = len(text)
			}
		}
	}
	line := func(parts []string) {
		var sb strings.Builder
		for i, p := range parts {
			if i > 0 {
				sb.WriteString(" | ")
			}
			sb.WriteString(p)
			for j := len(p); j < widths[i]; j++ {
				sb.WriteByte(' ')
			}
		}
		fmt.Println(sb.String())
	}
	names := make([]string, len(res.Columns))
	for i, c := range res.Columns {
		names[i] = c.Name
	}
	line(names)
	sep := make([]string, len(widths))
	for i, w := range widths {
		sep[i] = strings.Repeat("-", w)
	}
	fmt.Println(strings.Join(sep, "-+-"))
	for _, row := range cells {
		line(row)
	}
	fmt.Printf("(%d rows)\n", len(res.Rows))
}
