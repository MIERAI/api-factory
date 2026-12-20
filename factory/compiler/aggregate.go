package compiler

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/MIERAI/api-factory/runtime/aggexec"
	"github.com/MIERAI/api-factory/runtime/verify"

	"apifactory/factory/ir"
)

// AggregateFile: 聚合的表 + 平台表(请求编号、操作记录)的 DDL(R7 §3.1)。确定性生成,走项目的迁移流程
// (factory state-migration --from db/schema/zz_factory_aggregates.sql)。内容来自运行时(aggexec.PlatformSQL):
// 执行器的 SQL 和表的形状在同一个地方。
var AggregateFile = filepath.Join("db", "schema", aggexec.PlatformFile)

// writeAggregateSQL: 用到的每种聚合一张表(同一种聚合的声明必须一致)。没有聚合 → 删掉文件。
func writeAggregateSQL(apis []ir.API) error {
	byName := map[string]aggexec.Table{}
	for _, a := range apis {
		x := a.Aggregate
		if x == nil {
			continue
		}
		t := aggexec.Table{Name: x.Name, KeyColumn: x.KeyColumn, KeyType: x.KeyType}
		if prev, ok := byName[x.Name]; ok && prev != t {
			return fmt.Errorf("%s: 聚合 %s 的键和别的 API 里的不一致(%v / %v)", a.SpecPath, x.Name, prev, t)
		}
		byName[x.Name] = t
	}
	if len(byName) == 0 {
		if err := os.Remove(AggregateFile); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	tables := make([]aggexec.Table, 0, len(byName))
	for _, t := range byName {
		tables = append(tables, t)
	}
	sort.Slice(tables, func(i, j int) bool { return tables[i].Name < tables[j].Name })
	sql := aggexec.PlatformSQL(tables)
	if b, err := os.ReadFile(AggregateFile); err == nil && string(b) == sql {
		return nil
	}
	return os.WriteFile(AggregateFile, []byte(sql), 0o644)
}

// CounterFile: 计数标签的计数器的平台表(G7,docs/design/g7-code-verify.md §3.3)。内容来自运行时(verify.PlatformSQL)。
var CounterFile = filepath.Join("db", "schema", verify.PlatformFile)

// writeCounterSQL: 有计数标签的验证方式 → 写计数器的表;没有 → 删掉文件。
func writeCounterSQL(apis []ir.API) error {
	need := false
	for _, a := range apis {
		if a.Command != nil && a.Command.Verify.HasCounter() {
			need = true
		}
	}
	if !need {
		if err := os.Remove(CounterFile); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if b, err := os.ReadFile(CounterFile); err == nil && string(b) == verify.PlatformSQL {
		return nil
	}
	return os.WriteFile(CounterFile, []byte(verify.PlatformSQL), 0o644)
}
