package main

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

var pkgs = []string{
	"internal/kernel",
	"internal/trace",
	"internal/provider",
	"internal/profile",
	"pkg/relay",
}

func main() {
	var files []string
	for _, pkg := range pkgs {
		matches, err := filepath.Glob(filepath.Join(pkg, "*.go"))
		if err != nil {
			fatal(err)
		}
		files = append(files, matches...)
	}
	sort.Strings(files)

	fset := token.NewFileSet()
	var astBuf bytes.Buffer
	apiNarrow := 0
	apiCross := 0

	for _, path := range files {
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			fatal(err)
		}
		n := countExported(f)
		apiCross += n
		if strings.HasPrefix(path, "pkg/relay/") {
			apiNarrow += n
		}
		serializeStrippedAST(&astBuf, f)
	}

	raw := astBuf.Bytes()
	var gz bytes.Buffer
	gw, _ := gzip.NewWriterLevel(&gz, gzip.BestCompression)
	_, _ = gw.Write(raw)
	_ = gw.Close()

	zstdLen := compressExternal(raw, "zstd", "-19", "-q", "-c")
	xzLen := compressExternal(raw, "xz", "-9", "-c")
	if xzLen < 0 {
		xzLen = compressExternal(raw, "python3", "-c", "import sys,lzma;sys.stdout.buffer.write(lzma.compress(sys.stdin.buffer.read(),preset=9))")
	}

	zstdStr := "N/A"
	if zstdLen >= 0 {
		zstdStr = fmt.Sprintf("%d", zstdLen)
	}
	xzStr := "N/A"
	if xzLen >= 0 {
		xzStr = fmt.Sprintf("%d", xzLen)
	}

	fmt.Printf("L_ast_raw=%d L_ast_zstd=%s L_ast_lzma=%s L_ast_gzip=%d L_api_narrow=%d L_api_cross=%d\n",
		len(raw), zstdStr, xzStr, gz.Len(), apiNarrow, apiCross)
}

func countExported(f *ast.File) int {
	n := 0
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name.IsExported() {
				if d.Recv == nil || len(d.Recv.List) == 0 || isExportedTypeExpr(d.Recv.List[0].Type) {
					n++
				}
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					if s.Name.IsExported() {
						n++
					}
				case *ast.ValueSpec:
					for _, id := range s.Names {
						if id.IsExported() {
							n++
						}
					}
				}
			}
		}
	}
	return n
}

func isExportedTypeExpr(expr ast.Expr) bool {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return isExportedTypeExpr(t.X)
	case *ast.Ident:
		return t.IsExported()
	}
	return false
}

func serializeStrippedAST(buf *bytes.Buffer, f *ast.File) {
	ast.Inspect(f, func(n ast.Node) bool {
		if n == nil {
			buf.WriteByte(')')
			return false
		}
		buf.WriteByte('(')
		switch x := n.(type) {
		case *ast.Ident:
			buf.WriteString("Id")
		case *ast.BasicLit:
			buf.WriteString("Lit:")
			buf.WriteString(x.Kind.String())
			buf.WriteByte(':')
			buf.WriteString(x.Value)
		case *ast.BinaryExpr:
			buf.WriteString("Bin:")
			buf.WriteString(x.Op.String())
		case *ast.UnaryExpr:
			buf.WriteString("Un:")
			buf.WriteString(x.Op.String())
		case *ast.AssignStmt:
			buf.WriteString("Asg:")
			buf.WriteString(x.Tok.String())
		case *ast.IncDecStmt:
			buf.WriteString("Inc:")
			buf.WriteString(x.Tok.String())
		case *ast.BranchStmt:
			buf.WriteString("Br:")
			buf.WriteString(x.Tok.String())
		case *ast.GenDecl:
			buf.WriteString("Gen:")
			buf.WriteString(x.Tok.String())
		case *ast.ChanType:
			buf.WriteString("Chan")
		default:
			t := fmt.Sprintf("%T", n)
			buf.WriteString(strings.TrimPrefix(t, "*ast."))
		}
		return true
	})
	buf.WriteByte('\n')
}

func compressExternal(data []byte, name string, args ...string) int {
	if _, err := exec.LookPath(name); err != nil {
		return -1
	}
	cmd := exec.Command(name, args...)
	cmd.Stdin = bytes.NewReader(data)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return -1
	}
	return out.Len()
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
