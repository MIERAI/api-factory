// Package compiler 把式样书"理解透": 式样书 + 领域层 + proto + schema → API 计划(IR)+ 最终的 SQL。
//
// 只做语言无关的事情。SQL 的分析用 sqlc 的 json 输出,从不读任何语言的生成代码。
// 输出:
//   - db/queries/<id>.sql  (最终的 SQL,适配器用它生成各语言的查询代码)
//   - .factory/plan.json   (IR,下游所有环节的输入)
package compiler

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"apifactory/factory/cells"
	"apifactory/factory/core"
	"apifactory/factory/exits"
	"apifactory/factory/ir"
	"apifactory/factory/kinds"
	"apifactory/factory/protoload"
	"apifactory/factory/sources"
	"apifactory/factory/spec"
)

const queriesDir = "db/queries"

func Compile(specs []*spec.Spec) (*ir.Plan, error) {
	files, err := protoload.Load()
	if err != nil {
		return nil, err
	}
	methods := map[*spec.Spec]protoreflect.MethodDescriptor{}
	for _, s := range specs {
		p, _ := s.RPCParts()
		md, err := protoload.FindMethod(files, p.ProtoPackage, p.Service, p.Method)
		if err != nil {
			return nil, fmt.Errorf("%s: api.rpc: %w", s.Path, err)
		}
		methods[s] = md
	}

	// 第 0 遍: schema 目录(表/列/类型)
	a0, err := analyze(nil)
	if err != nil {
		return nil, err
	}
	cat := a0.catalog
	// 存储: JSON版本 的逻辑表: 列来自领域声明(自然键 NOT NULL),之后当普通的表用
	for _, s := range specs {
		if s.Domain == nil {
			continue
		}
		for name, e := range s.Domain.Entities {
			if e.Storage == nil {
				continue
			}
			if _, raw := cat.tables[e.Storage.Table]; !raw {
				return nil, fmt.Errorf("%s: 存储的原始表 %s 不在 db/schema 里", s.Domain.Path, e.Storage.Table)
			}
			src, ok := sources.ByKind(e.Storage.Kind) // 逻辑表的列由来源决定
			if !ok || src.Columns == nil {
				return nil, fmt.Errorf("%s: 存储 %s 不存在", s.Domain.Path, e.Storage.Kind)
			}
			var cols []catColumn
			for _, c := range src.Columns(e.Storage, e.NaturalKey) {
				cols = append(cols, catColumn{Name: c.Name, Type: c.SQLType, NotNull: c.NotNull})
			}
			cat.tables[name] = cols
		}
	}

	lib, err := cells.Load()
	if err != nil {
		return nil, err
	}
	keys, err := UniqueKeys() // 关联的 DRC: 对方的键列必须是唯一键
	if err != nil {
		return nil, err
	}

	// 声明 → 单元展开 → 流水线 → SQL(core 的 SQL 后端);逃生口的 SQL 原样使用
	plan := &ir.Plan{Version: ir.Version}
	apis := make([]ir.API, len(specs))
	final := map[string]string{}
	for i, s := range specs {
		md := methods[s]
		api, err := apiSkeleton(s, md, cat)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", s.Path, err)
		}
		if api.Command != nil { // 命令: 没有 SQL 文件 / 流水线(写操作作为数据,运行时执行)
			if err := commandIR(s, &api, cat, md); err != nil {
				return nil, fmt.Errorf("%s: %w", s.Path, err)
			}
			apis[i] = api
			continue
		}
		sql := strings.TrimRight(strings.TrimSpace(s.Datasource.SQL), ";")
		if sql == "" {
			if _, ok := cat.tables[s.Datasource.Table]; !ok {
				return nil, fmt.Errorf("%s: datasource.table: %q is not in db/schema/*.sql", s.Path, s.Datasource.Table)
			}
			view, lsteps, err := lookupView(s, cat, keys, lib) // 关联: 加的列也是来源的列(筛选 / 输出 / 排序)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", s.Path, err)
			}
			cols, err := selectColumns(s, md, view)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", s.Path, err)
			}
			filters, err := resolveFilters(s, md, view)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", s.Path, err)
			}
			for _, f := range filters {
				api.Filters = append(api.Filters, ir.Filter{Field: f.Name, Column: f.Column.Name, ColumnType: f.Column.Type, Op: f.Op, SQLOp: f.SQLOp, Presence: f.Presence, Columns: f.Columns, Grouped: f.Grouped})
			}
			if sh, err := shardOf(s, filters); err != nil {
				return nil, fmt.Errorf("%s: %w", s.Path, err)
			} else {
				api.Shard = sh
			}
			presence := map[string]bool{} // 请求字段 → 有没有 presence(派生参数的输入用)
			for j := 0; j < md.Input().Fields().Len(); j++ {
				fd := md.Input().Fields().Get(j)
				presence[string(fd.Name())] = fd.HasPresence()
			}
			pl, err := buildPipeline(s, lib, cols, filters, cat, view, lsteps, presence)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", s.Path, err)
			}
			q, err := core.ToSQL(pl, core.Options{ParamRef: core.Sqlc})
			if err != nil {
				return nil, fmt.Errorf("%s: %w", s.Path, err)
			}
			api.Pipeline = pl
			sql = q.Text
		}
		api.Query.SQL = sql
		apis[i] = api
		final[s.ID()] = queryFile(s, sql)
	}
	// 负载与热点: 共享数量的读改写 / 同时抢 / 默认的负载;同时抢: 是 → 分桶(db/schema/zz_factory_buckets.sql,表名换成视图)
	if plan.Buckets, err = hotIR(specs, apis, cat, keys, final); err != nil {
		return nil, err
	}
	// 当前状态表的 DDL(db/schema/zz_factory_current.sql): 下面的 sqlc 分析要看得到状态表
	if err := writeStateSQL(specs, apis, cat, lib); err != nil {
		return nil, err
	}
	// 聚合的表 + 请求编号 + 操作记录(db/schema/zz_factory_aggregates.sql;R7)
	if err := writeAggregateSQL(apis); err != nil {
		return nil, err
	}
	// 计数标签的计数器(db/schema/zz_factory_code_counters.sql;G7)
	if err := writeCounterSQL(apis); err != nil {
		return nil, err
	}
	// 逃生口的 SQL + 分页: SQL 对核心代数不透明,仍然用 keysetSQL 包一层(游标列的类型来自 sqlc 对基础查询的分析)
	escBase := map[string]string{}
	for i, s := range specs {
		if apis[i].Pipeline == nil && s.PatternKind() == "list_keyset" {
			escBase[s.ID()] = final[s.ID()]
		}
	}
	if len(escBase) > 0 {
		a1, err := analyze(escBase)
		if err != nil {
			return nil, err
		}
		for i, s := range specs {
			if _, ok := escBase[s.ID()]; !ok {
				continue
			}
			sql, err := keysetSQL(s, apis[i].Query.SQL, a1.queries[s.QueryName()].Columns)
			if err != nil {
				return nil, err
			}
			apis[i].Query.SQL = sql
			final[s.ID()] = queryFile(s, sql)
		}
	}
	a2, err := analyze(final)
	if err != nil {
		return nil, err
	}
	for i, s := range specs {
		if apis[i].Command != nil {
			continue
		}
		q := a2.queries[s.QueryName()]
		for _, c := range q.Columns {
			apis[i].Query.Columns = append(apis[i].Query.Columns, ir.Column{Name: c.Name, Type: c.Type, NotNull: c.NotNull})
		}
		for _, p := range q.Params {
			apis[i].Query.Params = append(apis[i].Query.Params, ir.Param{Name: p.Name, Type: p.Type, NotNull: p.NotNull})
		}
	}

	// 领域层的 enum(和 proto 的一致性在这里检查)
	seen := map[string]bool{}
	for _, s := range specs {
		for _, table := range specTables(s) {
			if table == "" || s.Domain == nil {
				continue
			}
			e, ok := s.Domain.Entities[table]
			if !ok {
				continue
			}
			if len(e.Pair) == 2 && !seen["pair:"+table] {
				seen["pair:"+table] = true
				plan.Pairs = append(plan.Pairs, ir.Pair{Table: table, A: e.Pair[0], B: e.Pair[1]})
			}
			if e.ShardBy != "" && !seen["shard:"+table] {
				seen["shard:"+table] = true
				plan.Shards = append(plan.Shards, ir.Shard{Table: table, Column: e.ShardBy})
			}
			var related []string // 关联 / 嵌套 / 子聚合的分库的表(验收把数据写进分库键对应的库)
			for _, l := range s.Datasource.Lookups {
				related = append(related, l.Table)
			}
			for _, n := range s.Datasource.Nests {
				related = append(related, n.Table)
				for _, l := range n.Lookups { // 嵌套里的关联的表
					related = append(related, l.Table)
				}
			}
			for _, a := range s.Datasource.ChildAggs {
				related = append(related, a.Table)
			}
			for _, t := range related {
				if le := s.Domain.Entities[t]; le.ShardWithParent && !seen["with:"+t] {
					seen["with:"+t] = true
					plan.ShardWithParent = append(plan.ShardWithParent, t)
				}
				if le := s.Domain.Entities[t]; le.ShardBy != "" && !seen["shard:"+t] {
					seen["shard:"+t] = true
					plan.Shards = append(plan.Shards, ir.Shard{Table: t, Column: le.ShardBy})
				}
				if le := s.Domain.Entities[t]; le.Storage != nil && !seen["storage:"+t] { // 关联 / 子表是逻辑表: 验收要按来源写物理表
					seen["storage:"+t] = true
					plan.Storages = append(plan.Storages, storageIR(t, le.NaturalKey, le.Storage))
				}
			}
			if st := e.Storage; st != nil && !seen["storage:"+table] {
				seen["storage:"+table] = true
				plan.Storages = append(plan.Storages, storageIR(table, e.NaturalKey, st))
			}
			cols := make([]string, 0, len(e.Columns))
			for c := range e.Columns {
				cols = append(cols, c)
			}
			sort.Strings(cols)
			for _, col := range cols {
				if e.Columns[col].Enum == nil || seen[table+"."+col] {
					continue
				}
				p, _ := s.RPCParts()
				en, err := resolveEnum(s.Domain, table, col, files, cat, p.ProtoPackage)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", s.Path, err)
				}
				seen[table+"."+col] = true
				plan.Enums = append(plan.Enums, *en)
			}
		}
	}

	plan.APIs = apis
	plan.Services = services(specs, methods)
	return plan, nil
}

// Write: 最终的 SQL → db/queries,IR → path。
// specTables: 式样书用到的表(数据来源;组合命令 = 操作写的表)。
func specTables(s *spec.Spec) []string {
	if c := s.Pattern.Command; c != nil && c.Machine != nil { // 状态机: 实体 + 载入的表
		out := []string{c.Machine.Entity}
		for _, l := range c.Machine.Loads {
			out = append(out, l.Table)
		}
		return out
	}
	if c := s.Pattern.Command; c != nil && len(c.Ops) > 0 {
		var out []string
		seen := map[string]bool{}
		for _, op := range c.Ops {
			if !seen[op.Table] {
				seen[op.Table] = true
				out = append(out, op.Table)
			}
		}
		return out
	}
	return []string{s.Datasource.Table}
}

func Write(plan *ir.Plan, path string) error {
	old, _ := filepath.Glob(filepath.Join(queriesDir, "*.sql"))
	for _, f := range old {
		_ = os.Remove(f) // 全量重新生成,删掉已不存在的式样书留下的查询
	}
	if err := os.MkdirAll(queriesDir, 0o755); err != nil {
		return err
	}
	for _, a := range plan.APIs {
		if a.Command != nil { // 命令没有查询
			continue
		}
		body := fmt.Sprintf("-- Code generated by factory from %s. DO NOT EDIT.\n\n-- name: %s :%s\n%s;\n", a.SpecPath, a.Query.Name, a.Query.Cardinality, a.Query.SQL)
		if err := os.WriteFile(filepath.Join(queriesDir, a.ID+".sql"), []byte(body), 0o644); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := WriteHotKeyRules(plan); err != nil { // 热键监控的告警规则(gen/observability/hotkeys.rules.yaml)
		return err
	}
	return ir.Save(plan, path)
}

func queryFile(s *spec.Spec, sql string) string {
	return fmt.Sprintf("-- name: %s :%s\n%s;\n", s.QueryName(), s.Cardinality(), sql)
}

// apiSkeleton: 和 SQL 无关的部分(消息、模式参数、样例、基础请求)。
func apiSkeleton(s *spec.Spec, md protoreflect.MethodDescriptor, cat *catalog) (ir.API, error) {
	p, _ := s.RPCParts()
	api := ir.API{
		ID: s.ID(), SpecPath: s.Path, Domain: p.Domain(),
		ProtoPackage: p.ProtoPackage, Service: p.Service, Method: p.Method,
		Summary: summary(md), Access: s.API.Access, Pattern: s.PatternKind(), Table: s.Datasource.Table,
		Request:  convMessage(md.Input(), 0),
		Response: convMessage(md.Output(), 0),
		Query: ir.Query{
			Name: s.QueryName(), Cardinality: s.Cardinality(), Escape: s.Datasource.SQL != "",
		},
	}
	ex, ok := exits.ByKind(s.PatternKind()) // 出口的注册表(factory/exits)
	if !ok {
		return api, fmt.Errorf("pattern %s 不存在", s.PatternKind())
	}
	if ex.IR != nil {
		if err := ex.IR(s, &api); err != nil {
			return api, err
		}
	}
	api.BaseRequest = baseRequest(s)
	api.Rename = s.Datasource.Rename
	return api, nil
}

// baseRequest: 第一个 code: OK 的人写用例的请求。
func baseRequest(s *spec.Spec) map[string]any {
	for _, c := range s.Acceptance.Cases {
		st := c.AllSteps()[0]
		if strings.EqualFold(st.Expect.Code, "OK") {
			out := map[string]any{}
			for k, v := range st.Request {
				if str, ok := v.(string); ok && strings.HasPrefix(str, "$") {
					continue
				}
				out[k] = v
			}
			return out
		}
	}
	return nil
}

func services(specs []*spec.Spec, methods map[*spec.Spec]protoreflect.MethodDescriptor) []ir.Service {
	byKey := map[string]ir.Service{}
	for _, s := range specs {
		p, _ := s.RPCParts()
		byKey[p.ProtoPackage+"."+p.Service] = ir.Service{ProtoPackage: p.ProtoPackage, Name: p.Service, Domain: p.Domain(), ProtoFile: methods[s].ParentFile().Path()}
	}
	out := make([]ir.Service, 0, len(byKey))
	for _, v := range byKey {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ProtoPackage+out[i].Name < out[j].ProtoPackage+out[j].Name })
	return out
}

// resolveEnum: 检查领域层的映射和 proto enum 一致。
func resolveEnum(d *spec.Domain, table, column string, files *protoregistry.Files, cat *catalog, protoPkg string) (*ir.Enum, error) {
	meta := d.Column(table, column)
	desc, err := files.FindDescriptorByName(protoreflect.FullName(meta.Enum.Proto))
	if err != nil {
		return nil, fmt.Errorf("domain enum %s.%s: proto %s: %w", table, column, meta.Enum.Proto, err)
	}
	ed, ok := desc.(protoreflect.EnumDescriptor)
	if !ok {
		return nil, fmt.Errorf("domain enum %s.%s: %s is not an enum", table, column, meta.Enum.Proto)
	}
	if string(ed.ParentFile().Package()) != protoPkg {
		return nil, fmt.Errorf("domain enum %s.%s: %s must be in package %s", table, column, meta.Enum.Proto, protoPkg)
	}
	col, ok := cat.column(table, column)
	if !ok {
		return nil, fmt.Errorf("domain enum %s.%s: column not in schema", table, column)
	}
	if t, ok := kinds.BySQL(col.Type); !ok || (t.Core != core.Int32 && t.Core != core.Int64) {
		return nil, fmt.Errorf("domain enum %s.%s: column type %s is not an integer type", table, column, col.Type)
	}
	e := &ir.Enum{Table: table, Column: column, ProtoEnum: meta.Enum.Proto, Name: string(ed.Name()), DBType: col.Type, OnUnknown: meta.OnUnknown}
	if p, ok := ed.Parent().(protoreflect.MessageDescriptor); ok {
		e.Parent = string(p.Name())
	}
	covered := map[string]bool{}
	for _, dbv := range meta.Enum.SortedDBValues() {
		name := meta.Enum.Values[dbv]
		v := ed.Values().ByName(protoreflect.Name(name))
		if v == nil {
			return nil, fmt.Errorf("domain enum %s.%s: %s is not a value of %s", table, column, name, meta.Enum.Proto)
		}
		if v.Number() == 0 {
			return nil, fmt.Errorf("domain enum %s.%s: %s is the zero value (reserved for UNSPECIFIED)", table, column, name)
		}
		if covered[name] {
			return nil, fmt.Errorf("domain enum %s.%s: %s is mapped from more than one DB value", table, column, name)
		}
		covered[name] = true
		e.Values = append(e.Values, ir.EnumValue{DB: dbv, Name: name, Number: int32(v.Number())})
	}
	for i := 0; i < ed.Values().Len(); i++ {
		v := ed.Values().Get(i)
		if v.Number() == 0 {
			e.Unspecified = string(v.Name())
			continue
		}
		if !covered[string(v.Name())] {
			return nil, fmt.Errorf("domain enum %s.%s: proto value %s has no DB value in the domain layer", table, column, v.Name())
		}
	}
	if e.Unspecified == "" {
		return nil, fmt.Errorf("proto enum %s has no zero value", meta.Enum.Proto)
	}
	return e, nil
}

func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}

func storageIR(view string, nk []string, st *spec.Storage) ir.Storage {
	out := ir.Storage{Kind: st.Kind, View: view, Table: st.Table, NaturalKey: nk, DataColumn: st.DataColumn, ActionColumn: st.ActionColumn,
		DeleteValue: st.DeleteValue, OrderBy: st.OrderBy}
	if ld := st.LogicalDelete; ld != nil {
		out.LogicalDeleteKey, out.LogicalDeleteValue = ld.Key, ld.Value
	}
	for _, f := range st.Fields {
		out.Fields = append(out.Fields, ir.StorageField{Name: f.Name, Key: f.JSONKey(), Type: f.Type, Column: f.Column})
	}
	return out
}

// shardOf: 分库的表的 API 必须用必填的「等于」固定分库键(一个请求只访问一个库)。
func shardOf(s *spec.Spec, filters []resolvedFilter) (*ir.Shard, error) {
	if s.Domain == nil {
		return nil, nil
	}
	e, ok := s.Domain.Entities[s.Datasource.Table]
	if ok && e.ShardWithParent {
		return nil, fmt.Errorf("表 %s 是 分库: 随父(没有分库键): 不能做数据来源,只能经由 关联 / 嵌套 / 子聚合 从分库的表访问", s.Datasource.Table)
	}
	if !ok || e.ShardBy == "" {
		return nil, nil
	}
	for _, f := range filters {
		if f.Column.Name == e.ShardBy && f.Op == "eq" && !f.Presence && !f.List {
			return &ir.Shard{Table: s.Datasource.Table, Column: e.ShardBy, Field: f.Name}, nil
		}
	}
	return nil, fmt.Errorf("表 %s 按 %s 分库: API 必须有一个必填的输入以「%s 等于」筛选(一个请求只访问一个库;跨库合并在工厂的边界外)", s.Datasource.Table, e.ShardBy, e.ShardBy)
}
