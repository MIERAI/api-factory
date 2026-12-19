package golang

// 聚合的纯函数闸门(R7 §5,⚖️ A3): prepare 的时候对规则包和它依赖的非标准库的包做类型检查。
//   - 禁止的导入: 浮点之外的不确定来源(crypto/*、reflect、unsafe、os、net、sync、context、math/rand、time 之外的时钟 …)
//     和运行时(runtime/aggregate 除外)、生成的数据库代码
//   - 禁止浮点: 任何 float32 / float64 / complex 类型的表达式或声明(跨平台的字节一致: 金额、比例用整数或定点数)
//   - 禁止的调用: time.Now / Since / Until / Sleep / After / Tick(现在只从 aggregate.Env 来)、go 语句
//   - aggregate.Reject 的原因码是常量时,必须是这个聚合声明过的(运行时把没声明的当 INTERNAL)
//
// 路径闸门(guard)只看 AI 改过的文件里的字符串;这里看类型,人写的规则包也一样检查。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"apifactory/factory/ir"
)

// aggregatePkg: 规则可以用的运行时的包(纯的: Env / Event / Reject / Rand)。
const aggregatePkg = runtimeModule + "/aggregate"

// aggForbiddenStd: 规则包(和它依赖的包)不能导入的标准库(前缀)。
var aggForbiddenStd = []string{
	"crypto", "reflect", "unsafe", "os", "net", "sync", "context", "math/rand", "runtime", "syscall", "io/fs",
	"database", "plugin", "log", "testing", "hash/maphash", "weak",
}

var aggForbiddenTimeCalls = map[string]bool{"Now": true, "Since": true, "Until": true, "Sleep": true, "After": true, "AfterFunc": true, "Tick": true, "NewTimer": true, "NewTicker": true}

type listedPkg struct {
	ImportPath string
	Dir        string
	GoFiles    []string
	CgoFiles   []string
	Imports    []string
	Export     string
	Standard   bool
	Error      *struct{ Err string }
}

// checkAggregateRules: 全部聚合的规则包(没有聚合 → 什么都不做)。
func checkAggregateRules(plan *ir.Plan) error {
	reasons := map[string]map[string]bool{} // 规则包 → 声明过的原因码(多种聚合共用一个包时取并集)
	for i := range plan.APIs {
		if x := plan.APIs[i].Aggregate; x != nil {
			if reasons[x.Package] == nil {
				reasons[x.Package] = map[string]bool{}
			}
			for _, r := range x.Reasons {
				reasons[x.Package][r] = true
			}
		}
	}
	if len(reasons) == 0 {
		return nil
	}
	roots := make([]string, 0, len(reasons))
	for p := range reasons {
		roots = append(roots, p)
	}
	sort.Strings(roots)
	problems, err := aggCheck(roots, reasons)
	if err != nil {
		return err
	}
	if len(problems) > 0 {
		return fmt.Errorf("聚合的规则包不纯(docs/design/r7-aggregates.md §5):\n  %s", strings.Join(problems, "\n  "))
	}
	return nil
}

func aggCheck(roots []string, reasons map[string]map[string]bool) ([]string, error) {
	cmd := exec.Command("go", append([]string{"list", "-e", "-export", "-deps", "-json"}, roots...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list %s: %v\n%s", strings.Join(roots, " "), err, stderr.String())
	}
	pkgs := map[string]*listedPkg{}
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var p listedPkg
		if err := dec.Decode(&p); err == io.EOF {
			break
		} else if err != nil {
			return nil, err
		}
		pkgs[p.ImportPath] = &p
	}
	// 从规则包出发,沿着非标准库的导入走(runtime/aggregate 是平台的纯的包: 不往里走)
	var problems []string
	seen := map[string]bool{}
	var order []string
	var walk func(path, from string)
	walk = func(path, from string) {
		if seen[path] {
			return
		}
		seen[path] = true
		p := pkgs[path]
		if p == nil {
			problems = append(problems, fmt.Sprintf("%s: 找不到包 %s", from, path))
			return
		}
		if p.Error != nil {
			problems = append(problems, fmt.Sprintf("%s: %s", path, p.Error.Err))
			return
		}
		if len(p.CgoFiles) > 0 {
			problems = append(problems, fmt.Sprintf("%s: 不能用 cgo", path))
		}
		order = append(order, path)
		for _, imp := range p.Imports {
			q := pkgs[imp]
			switch {
			case imp == aggregatePkg:
			case imp == "C":
			case q != nil && q.Standard:
				for _, f := range aggForbiddenStd {
					if imp == f || strings.HasPrefix(imp, f+"/") {
						problems = append(problems, fmt.Sprintf("%s: 不能导入 %s(纯函数: 只用 aggregate.Env 给的现在 / 随机)", path, imp))
					}
				}
			case strings.HasPrefix(imp, runtimeModule+"/"):
				problems = append(problems, fmt.Sprintf("%s: 运行时的包只能用 %s(现在导入了 %s)", path, aggregatePkg, imp))
			case strings.HasPrefix(imp, modulePath+"/gen/") || strings.HasPrefix(imp, modulePath+"/internal/handler/"):
				problems = append(problems, fmt.Sprintf("%s: 规则包不能导入生成的代码 / handler(%s)", path, imp))
			default:
				walk(imp, path)
			}
		}
	}
	for _, r := range roots {
		walk(r, r)
	}
	if len(problems) > 0 {
		return problems, nil
	}
	fset := token.NewFileSet()
	imp := importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		p := pkgs[path]
		if p == nil || p.Export == "" {
			return nil, fmt.Errorf("no export data for %s", path)
		}
		return os.Open(p.Export)
	})
	for _, path := range order {
		problems = append(problems, aggCheckPackage(fset, imp, pkgs[path], reasonsFor(path, roots, reasons))...)
	}
	return problems, nil
}

// reasonsFor: 规则包自己 → 它声明的原因码;依赖的包 → nil(不检查: 原因码的常量可以来自依赖的包,运行时兜底)。
func reasonsFor(path string, roots []string, reasons map[string]map[string]bool) map[string]bool {
	for _, r := range roots {
		if r == path {
			return reasons[r]
		}
	}
	return nil
}

func aggCheckPackage(fset *token.FileSet, imp types.Importer, p *listedPkg, reasons map[string]bool) []string {
	var problems []string
	var files []*ast.File
	for _, f := range p.GoFiles {
		af, err := parser.ParseFile(fset, filepath.Join(p.Dir, f), nil, parser.SkipObjectResolution)
		if err != nil {
			return []string{err.Error()}
		}
		files = append(files, af)
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
	conf := types.Config{Importer: imp}
	if _, err := conf.Check(p.ImportPath, fset, files, info); err != nil {
		return []string{fmt.Sprintf("%s: %v", p.ImportPath, err)}
	}
	where := func(pos token.Pos) string {
		at := fset.Position(pos)
		if wd, err := os.Getwd(); err == nil {
			if rel, err := filepath.Rel(wd, at.Filename); err == nil && !strings.HasPrefix(rel, "..") {
				at.Filename = rel
			}
		}
		return at.String()
	}
	seen := map[string]bool{}
	report := func(pos token.Pos, msg string) {
		if k := fmt.Sprint(pos, msg); !seen[k] {
			seen[k] = true
			problems = append(problems, where(pos)+": "+msg)
		}
	}
	isFloat := func(t types.Type) bool {
		b, ok := t.Underlying().(*types.Basic)
		return ok && b.Info()&(types.IsFloat|types.IsComplex) != 0 && b.Info()&types.IsUntyped == 0
	}
	for e, tv := range info.Types {
		if tv.Type != nil && isFloat(tv.Type) {
			report(e.Pos(), fmt.Sprintf("浮点(%s): 规则里不用浮点(⚖️ A3;用整数或定点数)", tv.Type))
		}
	}
	for id, obj := range info.Defs {
		if obj != nil && obj.Type() != nil && isFloat(obj.Type()) {
			report(id.Pos(), fmt.Sprintf("浮点(%s %s): 规则里不用浮点(⚖️ A3)", obj.Name(), obj.Type()))
		}
	}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.GoStmt:
				report(x.Pos(), "go 语句: 纯函数不开 goroutine")
			case *ast.SelectorExpr:
				if fn, ok := info.Uses[x.Sel].(*types.Func); ok && fn.Pkg() != nil && fn.Pkg().Path() == "time" && aggForbiddenTimeCalls[fn.Name()] {
					report(x.Pos(), "time."+fn.Name()+": 现在只从 aggregate.Env 来")
				}
			case *ast.CallExpr:
				if reasons == nil || len(x.Args) == 0 {
					return true
				}
				if fn := calleeFunc(info, x.Fun); fn != nil && fn.Pkg() != nil && fn.Pkg().Path() == aggregatePkg && fn.Name() == "Reject" {
					if tv, ok := info.Types[x.Args[0]]; ok && tv.Value != nil && tv.Value.Kind() == constant.String {
						if code := constant.StringVal(tv.Value); !reasons[code] {
							report(x.Pos(), fmt.Sprintf("原因码 %s 没有在 聚合.yaml 的 原因码 里声明(运行时会当成 INTERNAL)", code))
						}
					}
				}
			}
			return true
		})
	}
	sort.Strings(problems)
	return problems
}

func calleeFunc(info *types.Info, fun ast.Expr) *types.Func {
	switch f := fun.(type) {
	case *ast.SelectorExpr:
		fn, _ := info.Uses[f.Sel].(*types.Func)
		return fn
	case *ast.Ident:
		fn, _ := info.Uses[f].(*types.Func)
		return fn
	}
	return nil
}
