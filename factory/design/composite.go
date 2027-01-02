package design

// 组合命令(命令工厂 R3-2)的设计稿: 操作的列表(新建 / 幂等新建 / 更新 / 删除,一个事务)、条件更新的 条件 / 不满足、
// 幂等新建的 键、后面的操作引用前面操作的返回值(操作名.列)、输出的 来自(操作名.列 / 操作名.新建)。
// 这里检查表 / 列 / 主键 / 唯一键 / 类型,把表达式规范化(枚举的值名 → 数据库值,现在 → now())写进 spec。

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"apifactory/factory/command"
	"apifactory/factory/compiler"
	"apifactory/factory/exits"
	"apifactory/factory/spec"
)

var placeholderInMsg = regexp.MustCompile(`\{([^{}]+)\}`)

// compositeOps: 组合命令的输入和操作。
func (c *ctx) compositeOps(a *API, e *errs) {
	cmd := a.Pattern.Command
	handler := a.Kind == "message"
	if a.Source != "" {
		e.add(1, "组合命令: 不写 数据来源(每个操作写自己的表)")
	}
	if len(a.Where) > 0 || len(a.Lookups)+len(a.Nests)+len(a.ChildAggs) > 0 || len(a.Derived) > 0 {
		e.add(1, "组合命令: 不能写 固定条件 / 关联 / 嵌套 / 子聚合 / 派生参数")
	}
	inputs := map[string]*Input{}
	listUse := map[string]bool{} // 组合命令的组列表: 操作的 每项 / 原样发出(R5)
	for _, op := range cmd.Ops {
		if op.Each != "" {
			listUse[op.Each] = true
		}
	}
	for _, em := range cmd.Emit {
		for _, v := range em.Values {
			listUse[strings.TrimPrefix(strings.TrimSpace(v.Expr), command.InputPrefix)] = true
		}
	}
	for _, in := range a.Inputs {
		inputs[in.Name] = in
		switch {
		case in.Write != "" || in.Key != "" || in.Lock != "" || in.Filter != "":
			e.add(in.Line, "输入 %s: 组合命令的输入不写 写入 / 键 / 乐观锁 / 筛选(操作里用 输入.%s 引用)", in.Name, in.Name)
		case handler && in.Type == GroupListType: // 消息的列表: 每项 / 原样发出
		case !handler && in.Type == GroupListType && listUse[in.Name]: // 组合命令的组列表: 操作的 每项 / 原样发出
		case strings.HasSuffix(in.Type, "列表") || in.Type == GroupListType:
			e.add(in.Line, "输入 %s: 组合命令的输入是列表时,要有操作写 每项: 输入.%s(或者原样写进发出的消息);普通的列表还不支持", in.Name, in.Name)
		}
	}
	optionalOK := map[string]bool{} // 可以不传的输入: 只能直接作为 新建 / 幂等新建 的值(不传 = 不写这一列: 默认值 / 空)
	for name, in := range inputs {
		if in.Required {
			continue
		}
		ok := c.d.Enum(in.Type) == nil
		uses := 0
		for _, op := range cmd.Ops {
			all := append(append([]spec.ColExpr{}, op.Key...), op.Values...)
			if op.Lock != nil {
				all = append(all, *op.Lock)
			}
			for _, x := range all {
				if !strings.Contains(x.Expr, command.InputPrefix+name) {
					continue
				}
				uses++
				if strings.TrimSpace(x.Expr) != command.InputPrefix+name || (op.Kind != "insert" && op.Kind != "insert_idempotent") || containsCol(op.Key, x.Column) || contains(op.Conflict, x.Column) {
					ok = false
				}
			}
			if strings.Contains(op.Cond, command.InputPrefix+name) {
				ok = false
			}
		}
		optionalOK[name] = ok && uses > 0
		if handler && uses == 0 { // 契约的可选字段: 只在 发出 / 结果 里用(或者不用)
			continue
		}
		if !optionalOK[name] {
			e.add(in.Line, "输入 %s: 组合命令里可以不传的输入只能直接写进 新建 / 幂等新建 的值(不是键、不在条件和运算里、不是枚举);其他的用法要 必填: 是", name)
		}
	}
	used := map[string]bool{}
	inputType := func(name string) (string, error) {
		in := inputs[name]
		if in == nil {
			return "", fmt.Errorf("输入.%s: 没有这个输入", name)
		}
		used[name] = true
		if in.Type == GroupListType {
			return "", fmt.Errorf("输入.%s 是列表: 每项 的操作里用 项.字段", name)
		}
		return c.inputSQL(in)
	}
	var itemType func(string) (string, error) // 每项: 元素的字段
	if cmd.Each != "" {
		if in := inputs[cmd.Each]; in != nil && in.Type == GroupListType {
			used[cmd.Each] = true
			itemType = func(name string) (string, error) {
				for _, g := range in.Group {
					if g.Name == name {
						return c.inputSQL(g)
					}
				}
				return "", fmt.Errorf("项.%s: 列表 %s 的元素没有字段 %s", name, cmd.Each, name)
			}
		}
	}
	var verified func(string) (string, bool) // 验证(G7): 验证.名字 → 类型
	if v := cmd.Verify; v != nil {
		verified = c.verifyCheck(a, v, inputs, used, handler, e)
	}
	gens := map[string]bool{} // 生成(G2): 名字 → 声明了
	for _, g := range cmd.Gens {
		switch {
		case !isGenName(g.Name):
			e.add(1, "生成 %s: 名字写英文字母、数字、_(字母开头)", g.Name)
		case gens[g.Name]:
			e.add(1, "生成 %s: 名字重复", g.Name)
		}
		gens[g.Name] = true
	}
	genUsed := map[string]bool{}
	uniques, err := compiler.UniqueKeys()
	if err != nil {
		e.add(1, "%v", err)
	}
	tables := map[string]string{} // 操作名 → 表
	kinds := map[string]string{}  // 操作名 → 种类(G5: 操作名.已更新 / 操作名.新建)
	maybe := map[string]bool{}    // 可能没有执行的操作(仅当 / 找不到时: 跳过): 后面不能引用它的列
	blockOf := map[string]int{}   // 每项 的操作 → 循环(第一个操作的下标 + 1;0 = 不在循环里)
	block := 0
	for i := range cmd.Ops {
		op := &cmd.Ops[i]
		where := "操作 " + op.Name
		if op.Each != "" { // 操作的 每项(R5): 连续的同一个 每项 = 一个循环
			if i == 0 || cmd.Ops[i-1].Each != op.Each {
				block = i + 1
			}
			in := inputs[op.Each]
			switch {
			case handler:
				e.add(1, "%s: 消息处理器的 每项 写在 API 上(每项: 消息.列表),不写在操作上", where)
			case in == nil || in.Type != GroupListType:
				e.add(1, "%s: 每项 %s 不是组列表的输入", where, op.Each)
			default:
				used[op.Each] = true
				op.EachKey = in.Unique
			}
		} else {
			block = 0
		}
		curBlock := block
		opItem := itemType
		if in := inputs[op.Each]; op.Each != "" && in != nil && in.Type == GroupListType {
			opItem = func(name string) (string, error) {
				for _, g := range in.Group {
					if g.Name == name {
						return c.inputSQL(g)
					}
				}
				return "", fmt.Errorf("项.%s: 列表 %s 的元素没有字段 %s", name, op.Each, name)
			}
		}
		t := c.d.Tables[op.Table]
		if _, ok := c.cat[op.Table]; !ok || t == nil {
			e.add(1, "%s: 表 %s 不是这个领域的表(领域.yaml 的 表 + db/schema)", where, op.Table)
			continue
		}
		if t.Storage != nil {
			e.add(1, "%s: 表 %s 是 存储: JSON版本 的逻辑表,不能直接写", where, op.Table)
		}
		if t.Policy == "versioned" && (op.Kind == "update" || op.Kind == "delete") {
			e.add(1, "%s: 表 %s 的更新方式是 只追加,不能更新 / 删除", where, op.Table)
		}
		colType := func(col string) (string, bool) {
			cc, ok := c.column(op.Table, col)
			return cc.Type, ok
		}
		sc := command.Scope{
			Actor: true, // 请求的命令: 可以写 登录者
			Zone:  c.d.TZ,
			Table: op.Table,
			Ref: func(ref, col string) (string, error) {
				rt, ok := tables[ref]
				if !ok {
					return "", fmt.Errorf("%s.%s: %s 不是前面的操作(只能引用写在前面的操作)", ref, col, ref)
				}
				if b := blockOf[ref]; b != 0 && b != curBlock {
					return "", fmt.Errorf("%s.%s: %s 是 每项 的操作(每个元素一次),只能在同一个 每项 里引用", ref, col, ref)
				}
				if k := kinds[ref]; k == "update_many" || k == "delete_many" { // G13: 多行没有「这一行」
					return "", fmt.Errorf("%s.%s: %s 改的是多行,不能引用它的列(可以写 %s.%s / %s.%s)", ref, col, ref, ref, exits.CountWord, ref, exits.UpdatedWord)
				}
				if maybe[ref] {
					return "", fmt.Errorf("%s.%s: %s 可能没有执行(仅当 / 找不到时: 跳过),不能引用它的列(可以写 %s.%s)", ref, col, ref, ref, exits.UpdatedWord)
				}
				cc, ok := c.column(rt, col)
				if !ok {
					return "", fmt.Errorf("%s.%s: 表 %s 没有列 %s", ref, col, rt, col)
				}
				return cc.Type, nil
			},
			Input:   inputType,
			Item:    opItem,
			RefEnum: c.refEnum(tables),
			Env:     handler,
			Flag: func(ref, flag string) error { // G5: 值里的 操作名.已更新 / 操作名.新建
				if handler {
					return fmt.Errorf("%s.%s 只能写在请求的组合命令里", ref, flag)
				}
				k, ok := kinds[ref]
				switch {
				case !ok:
					return fmt.Errorf("%s.%s: %s 不是前面的操作", ref, flag, ref)
				case blockOf[ref] != 0:
					return fmt.Errorf("%s.%s: %s 是 每项 的操作(每个元素一次)", ref, flag, ref)
				case flag == exits.UpdatedWord && !exits.UpdatesRows(k), flag == exits.CreatedWord && k != "insert_idempotent":
					return fmt.Errorf("%s.%s: 已更新 只用于 更新 / 更新多行 / 删除多行,新建 只用于 幂等新建", ref, flag)
				case flag == exits.CountWord && k != "update_many" && k != "delete_many":
					return fmt.Errorf("%s.%s: 行数 只用于 更新多行 / 删除多行", ref, flag)
				}
				return nil
			},
			Gen: func(name string) bool {
				genUsed[name] = gens[name]
				return gens[name]
			},
			Verified: verified,
			Enum: func(table, col, name string) (string, bool) {
				tt := c.d.Tables[table]
				if tt == nil || tt.ColEnum[col] == "" {
					return "", false
				}
				for _, v := range c.d.Enum(tt.ColEnum[col]).Values {
					if v.Name == name {
						return strconv.FormatInt(v.DB, 10), true
					}
				}
				return "", false
			},
			EnumOf: func(table, col string) bool {
				tt := c.d.Tables[table]
				return tt != nil && tt.ColEnum[col] != ""
			},
		}
		// 值: 列 ← 表达式(want = 列的类型;枚举的列 = enum:表.列)
		norm := func(what string, x *spec.ColExpr, rowCols bool) {
			cc, ok := c.column(op.Table, x.Column)
			if !ok {
				e.add(1, "%s: %s %s 不是表 %s 的列", where, what, x.Column, op.Table)
				return
			}
			tree, err := command.ParseExpr(x.Expr, false)
			if err != nil {
				e.add(1, "%s: %s %s: %v", where, what, x.Column, err)
				return
			}
			want, wt, wc := cc.Type, "", ""
			if sc.EnumOf(op.Table, x.Column) {
				want, wt, wc = "enum:"+op.Table+"."+x.Column, op.Table, x.Column
			}
			s2 := sc
			if rowCols {
				s2.Column = colType
			}
			if err := command.Resolve(tree, s2, want, wt, wc); err != nil {
				e.add(1, "%s: %s %s = %s: %v", where, what, x.Column, x.Expr, err)
				return
			}
			x.Expr = command.Format(tree)
		}
		seen := map[string]string{}
		mark := func(what, col string) {
			if prev, dup := seen[col]; dup {
				e.add(1, "%s: 列 %s 写了两次(%s、%s)", where, col, prev, what)
			}
			seen[col] = what
		}
		switch op.Kind {
		case "insert", "insert_idempotent":
			for j := range op.Values {
				mark("值", op.Values[j].Column)
				norm("值", &op.Values[j], false)
			}
			if op.Kind == "insert_idempotent" {
				if !isUniqueKey(uniques[op.Table], t.PrimaryKey, op.Conflict) {
					e.add(1, "%s: 幂等新建 的 键 %v 必须正好是表 %s 的主键或唯一约束(冲突只认这个键)", where, op.Conflict, op.Table)
				}
				for _, k := range op.Conflict {
					if _, ok := seen[k]; !ok {
						e.add(1, "%s: 幂等新建 的键 %s 要写在 值 里(按它找已有的行)", where, k)
					}
					if cc, ok := c.column(op.Table, k); ok && !cc.NotNull {
						e.add(1, "%s: 幂等新建 的键 %s 可能为空(空值不冲突,会重复插入): 列要 NOT NULL", where, k)
					}
				}
			}
		case "update", "delete":
			for j := range op.Key {
				mark("键", op.Key[j].Column)
				norm("键", &op.Key[j], false)
			}
			got := map[string]bool{}
			for _, k := range op.Key {
				got[k.Column] = true
			}
			okPK := len(got) == len(t.PrimaryKey)
			for _, p := range t.PrimaryKey {
				okPK = okPK && got[p]
			}
			if !okPK {
				e.add(1, "%s: 键 必须正好是表 %s 的主键 %v(按键 = 最多一行)", where, op.Table, t.PrimaryKey)
			}
			for j := range op.Values {
				mark("设置", op.Values[j].Column)
				norm("设置", &op.Values[j], true)
				if got[op.Values[j].Column] {
					e.add(1, "%s: 不能 设置 主键的列 %s", where, op.Values[j].Column)
				}
			}
			if op.Lock != nil {
				mark("乐观锁", op.Lock.Column)
				if cc, ok := c.column(op.Table, op.Lock.Column); !ok || (cc.Type != "int4" && cc.Type != "int8") {
					e.add(1, "%s: 乐观锁 的列 %s 必须是表的整数列", where, op.Lock.Column)
				}
				if !strings.HasPrefix(op.Lock.Expr, command.InputPrefix) {
					e.add(1, "%s: 乐观锁 的值写 输入.x(读到的版本号)", where)
				}
				norm("乐观锁", op.Lock, false)
			}
			if op.Cond != "" {
				tree, err := command.ParseExpr(op.Cond, true)
				if err == nil {
					s2 := sc
					s2.Column = colType
					s2.Flag = nil // 条件里不能写 操作名.已更新(写在值里)
					err = command.Resolve(tree, s2, "", "", "")
				}
				if err != nil {
					e.add(1, "%s: 条件: %v", where, err)
				} else {
					op.Cond = command.Format(tree)
				}
			}
			for _, m := range placeholderInMsg.FindAllStringSubmatch(op.NotFound, -1) {
				if inputs[m[1]] == nil {
					e.add(1, "%s: 找不到时 的 {%s} 不是输入", where, m[1])
				}
			}
		}
		if op.Kind == "update_many" || op.Kind == "delete_many" { // G13: 按条件改 / 删多行
			c.manyOp(a, op, sc, colType, handler, norm, mark, e)
		}
		if op.Kind == "check" || op.Kind == "upsert" { // G7: 只读的检查 / 新建或更新
			if handler || op.Each != "" || op.Only != "" {
				e.add(1, "%s: 检查 / 新建或更新 只能用在请求的组合命令里(不能写 每项 / 仅当)", where)
			}
			if op.Kind == "check" {
				for j := range op.Key {
					mark("键", op.Key[j].Column)
					norm("键", &op.Key[j], false)
				}
				got := map[string]bool{}
				for _, k := range op.Key {
					got[k.Column] = true
				}
				okPK := len(got) == len(t.PrimaryKey)
				for _, p := range t.PrimaryKey {
					okPK = okPK && got[p]
				}
				if !okPK {
					e.add(1, "%s: 检查 的 键 必须正好是表 %s 的主键 %v", where, op.Table, t.PrimaryKey)
				}
				if len(op.Values) > 0 || op.Lock != nil || len(op.Conflict) > 0 {
					e.add(1, "%s: 检查 只读: 不写 值 / 设置 / 乐观锁", where)
				}
				if op.NotFound == "" {
					e.add(1, "%s: 检查 要写 找不到时(一句话,或者 { 原因: …, 错误: … })", where)
				}
			} else {
				for j := range op.Values {
					mark("值", op.Values[j].Column)
					norm("值", &op.Values[j], false)
				}
				if !isUniqueKey(uniques[op.Table], t.PrimaryKey, op.Conflict) {
					e.add(1, "%s: 新建或更新 的 键 %v 必须正好是表 %s 的主键或唯一约束", where, op.Conflict, op.Table)
				}
				for _, k := range op.Conflict {
					if _, ok := seen[k]; !ok {
						e.add(1, "%s: 新建或更新 的键 %s 要写在 值 里", where, k)
					}
					if cc, ok := c.column(op.Table, k); ok && !cc.NotNull {
						e.add(1, "%s: 新建或更新 的键 %s 可能为空(空值不冲突): 列要 NOT NULL", where, k)
					}
				}
				if len(op.Values) <= len(op.Conflict) {
					e.add(1, "%s: 新建或更新 的 值 里除了键还要有列(有了那一行时更新它们)", where)
				}
				if len(op.Key) > 0 || op.Lock != nil || op.NotFound != "" || op.NotFoundSkip {
					e.add(1, "%s: 新建或更新 不写 找不到时 / 乐观锁;键 写成列的列表([列, …])", where)
				}
			}
			if op.Cond != "" {
				tree, err := command.ParseExpr(op.Cond, true)
				if err == nil {
					s2 := sc
					s2.Column = colType // 检查: 这一行;新建或更新: 已有的那一行(更新之前)
					s2.Flag = nil
					err = command.Resolve(tree, s2, "", "", "")
				}
				if err != nil {
					e.add(1, "%s: 条件: %v", where, err)
				} else {
					op.Cond = command.Format(tree)
				}
			}
		}
		if op.Cond != "" && op.Kind != "update" && op.Kind != "update_many" && op.Kind != "delete_many" && op.Kind != "check" && op.Kind != "upsert" {
			e.add(1, "%s: 条件 只能用于 更新 / 更新多行 / 删除多行 / 检查 / 新建或更新", where)
		}
		if op.Only != "" {
			ref, flag, _ := strings.Cut(op.Only, ".")
			kind := ""
			for _, prev := range cmd.Ops[:i] {
				if prev.Name == ref {
					kind = prev.Kind
				}
			}
			switch {
			case kind == "":
				e.add(1, "%s: 仅当 %s: %s 不是前面的操作", where, op.Only, ref)
			case flag == exits.CreatedWord && kind != "insert_idempotent", flag == exits.UpdatedWord && !exits.UpdatesRows(kind):
				e.add(1, "%s: 仅当 %s: %s.新建 只用于 幂等新建,%s.已更新 只用于 更新 / 更新多行 / 删除多行", where, op.Only, ref, ref)
			case flag != exits.CreatedWord && flag != exits.UpdatedWord:
				e.add(1, "%s: 仅当 写 操作名.新建(前面的幂等新建真的插入了)或 操作名.已更新(前面的更新真的更新了)", where)
			}
		}
		if op.Skip && op.Kind != "update" {
			e.add(1, "%s: 不满足: 跳过 只能用于 更新", where)
		}
		if op.NotFoundSkip { // G5
			switch {
			case handler:
				e.add(1, "%s: 找不到时: 跳过 只能用在请求的组合命令里(消息处理器: 找不到 = 毒消息)", where)
			case op.Kind != "update" && op.Kind != "delete":
				e.add(1, "%s: 找不到时: 跳过 只能用于 更新 / 删除", where)
			case op.Each != "":
				e.add(1, "%s: 每项 的操作不能写 找不到时: 跳过", where)
			}
		}
		if _, dup := tables[op.Name]; dup {
			e.add(1, "%s: 操作名重复", where)
		}
		tables[op.Name] = op.Table
		kinds[op.Name] = op.Kind
		maybe[op.Name] = op.NotFoundSkip || (!handler && op.Only != "")
		blockOf[op.Name] = curBlock
	}
	for _, em := range cmd.Emit { // 发出: 每项 的操作的返回值不能用(哪一个元素?)
		for _, v := range em.Values {
			if tree, err := command.ParseExpr(v.Expr, false); err == nil {
				for _, r := range command.Refs(tree) {
					if blockOf[r[0]] != 0 {
						e.add(1, "发出 %s.%s: %s 是 每项 的操作,它的返回值不能写进发出的消息(原样发出 输入.列表)", em.Type, v.Column, r[0])
					}
				}
			}
		}
	}
	for _, em := range cmd.Emit { // G13: 发出 的 仅当(那个操作真的改了 / 真的插入了才发)
		if em.Only == "" {
			continue
		}
		ref, flag, _ := strings.Cut(em.Only, ".")
		k, ok := kinds[ref]
		switch {
		case handler:
			e.add(1, "发出 %s: 仅当 只能写在请求的组合命令的 发出 里", em.Type)
		case !ok:
			e.add(1, "发出 %s: 仅当 %s: %s 不是操作", em.Type, em.Only, ref)
		case blockOf[ref] != 0:
			e.add(1, "发出 %s: 仅当 %s: %s 是 每项 的操作(每个元素一次)", em.Type, em.Only, ref)
		case flag == exits.UpdatedWord && exits.UpdatesRows(k), flag == exits.CreatedWord && k == "insert_idempotent":
		default:
			e.add(1, "发出 %s: 仅当 写 操作名.已更新(更新 / 更新多行 / 删除多行 真的改了)或 操作名.新建(幂等新建真的插入了)", em.Type)
		}
	}
	c.messaging(a, inputs, inputType, itemType, tables, e) // 发出 / 结果 / 可重入(message_ops.go)
	for _, in := range a.Inputs {
		if handler { // 消息处理器的输入 = 契约的字段: 不用也可以
			break
		}
		if !used[in.Name] && inputs[in.Name] != nil {
			e.add(in.Line, "输入 %s: 没有操作用到它", in.Name)
		}
	}
	// 输出: 来自 操作名.列 / 操作名.新建 / 生成.名字
	cmd.Output = nil
	for _, o := range a.Outputs {
		ref, col, ok := strings.Cut(o.From, ".")
		if !ok {
			e.add(o.Line, "输出 %s: 组合命令的输出要写 来自: 操作名.列(或 操作名.新建 / 生成.名字)", o.Name)
			continue
		}
		if ref+"." == command.GenPrefix { // 生成的码(G2): 原文只出现在这次的响应里
			if !gens[col] {
				e.add(o.Line, "输出 %s: 来自 %s: 生成 里没有 %s", o.Name, o.From, col)
				continue
			}
			genUsed[col] = true
			cmd.Output = append(cmd.Output, spec.OutputFrom{Field: o.Name, Gen: col})
			continue
		}
		var kind string
		for _, op := range cmd.Ops {
			if op.Name == ref {
				kind = op.Kind
			}
		}
		switch {
		case kind == "":
			e.add(o.Line, "输出 %s: 来自 %s: 没有操作 %s", o.Name, o.From, ref)
			continue
		case blockOf[ref] != 0:
			e.add(o.Line, "输出 %s: 来自 %s: %s 是 每项 的操作(每个元素一次),不能作为输出", o.Name, o.From, ref)
			continue
		case col == exits.CreatedWord && kind != "insert_idempotent":
			e.add(o.Line, "输出 %s: 来自 %s: 新建 只有 幂等新建 有", o.Name, o.From)
			continue
		case col == exits.CreatedWord:
			cmd.Output = append(cmd.Output, spec.OutputFrom{Field: o.Name, Op: ref, Created: true})
			continue
		case col == exits.UpdatedWord && !exits.UpdatesRows(kind):
			e.add(o.Line, "输出 %s: 来自 %s: 已更新 只有 更新 / 更新多行 / 删除多行 有", o.Name, o.From)
			continue
		case col == exits.UpdatedWord: // G5: 是否真的更新了(找不到 / 条件不成立 + 跳过 = 否;G13: 多行 = 行数 > 0)
			cmd.Output = append(cmd.Output, spec.OutputFrom{Field: o.Name, Op: ref, Updated: true})
			continue
		case col == exits.CountWord && kind != "update_many" && kind != "delete_many":
			e.add(o.Line, "输出 %s: 来自 %s: 行数 只有 更新多行 / 删除多行 有", o.Name, o.From)
			continue
		case col == exits.CountWord: // G13: 碰到了几行
			cmd.Output = append(cmd.Output, spec.OutputFrom{Field: o.Name, Op: ref, Count: true})
			continue
		case kind == "update_many" || kind == "delete_many":
			e.add(o.Line, "输出 %s: 来自 %s: %s 改的是多行,只能输出 %s.%s / %s.%s", o.Name, o.From, ref, ref, exits.CountWord, ref, exits.UpdatedWord)
			continue
		case maybe[ref]:
			e.add(o.Line, "输出 %s: 来自 %s: %s 可能没有执行(仅当 / 找不到时: 跳过),只能输出 %s.%s", o.Name, o.From, ref, ref, exits.UpdatedWord)
			continue
		}
		if _, ok := c.column(tables[ref], col); !ok {
			e.add(o.Line, "输出 %s: 来自 %s: 表 %s 没有列 %s", o.Name, o.From, tables[ref], col)
			continue
		}
		cmd.Output = append(cmd.Output, spec.OutputFrom{Field: o.Name, Op: ref, Column: col})
	}
	for _, g := range cmd.Gens {
		if !genUsed[g.Name] {
			e.add(1, "生成 %s: 没有操作 / 输出用到它", g.Name)
		}
	}
	if len(cmd.Gens) > 0 {
		genOut := false
		for _, o := range cmd.Output {
			genOut = genOut || o.Gen != ""
		}
		if !genOut { // 码只在响应里出现一次: 没有输出 = 谁都拿不到原文
			e.add(1, "生成: 组合命令要把生成的码写进输出(来自: 生成.名字;数据库只存摘要)")
		}
	}
}

// isGenName: 生成 的名字(英文字母、数字、_,字母开头)。
func isGenName(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '_' || i > 0 && r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

// compositeFields: 组合命令的响应字段(类型 = 来源的列;新建 = 布尔)。
func (c *ctx) compositeFields(a *API, e *errs) []*field {
	cmd := a.Pattern.Command
	tables := map[string]string{}
	for _, op := range cmd.Ops {
		tables[op.Name] = op.Table
	}
	byField := map[string]spec.OutputFrom{}
	for _, o := range cmd.Output {
		byField[o.Field] = o
	}
	var out []*field
	for _, o := range a.Outputs {
		src, ok := byField[o.Name]
		if !ok {
			continue // 已经报过错
		}
		if o.Type != "" {
			e.add(o.Line, "输出 %s: 组合命令的输出不写 类型(= 来源的列的类型)", o.Name)
		}
		f := &field{Name: o.Name, Desc: o.Desc}
		if src.Gen != "" { // 生成的码: 文本
			f.Type, f.kind = "string", "string"
			out = append(out, f)
			continue
		}
		if src.Created || src.Updated {
			f.Type, f.kind = "bool", "bool"
			out = append(out, f)
			continue
		}
		if src.Count { // G13: 行数(≤ 上限 1000: int32,JSON 里是数字)
			f.Type, f.kind = "int32", "int"
			out = append(out, f)
			continue
		}
		pt, kind, opt, err := c.columnField(tables[src.Op], src.Column)
		if err != nil {
			e.add(o.Line, "输出 %s: %v", o.Name, err)
			continue
		}
		f.Type, f.kind, f.Optional = pt, kind, opt
		out = append(out, f)
	}
	return out
}

func containsCol(xs []spec.ColExpr, col string) bool {
	for _, x := range xs {
		if x.Column == col {
			return true
		}
	}
	return false
}

// isUniqueKey: cols 正好是主键或某个唯一键(顺序无关)。
func isUniqueKey(uniques [][]string, pk, cols []string) bool {
	same := func(a, b []string) bool {
		if len(a) != len(b) {
			return false
		}
		m := map[string]bool{}
		for _, x := range a {
			m[x] = true
		}
		for _, x := range b {
			if !m[x] {
				return false
			}
		}
		return true
	}
	if same(pk, cols) {
		return true
	}
	for _, u := range uniques {
		if same(u, cols) {
			return true
		}
	}
	return false
}

// compositeTables: 组合命令写的表(准备数据里没写 = 空表;之后 / 状态比较的对象)。
func compositeTables(cmd *spec.Command) []string {
	var out []string
	seen := map[string]bool{}
	for _, op := range cmd.Ops {
		if !seen[op.Table] {
			seen[op.Table] = true
			out = append(out, op.Table)
		}
	}
	return out
}

// verifyCheck: 验证(G7)的设计检查: 码 = 必填、文本、敏感 的输入,只写在 验证 里;方式的密钥、路径。返回 验证.名字 的类型。
func (c *ctx) verifyCheck(a *API, v *spec.Verify, inputs map[string]*Input, used map[string]bool, handler bool, e *errs) func(string) (string, bool) {
	if handler {
		e.add(1, "验证 只能用在请求的组合命令里")
	}
	in := inputs[v.Code]
	switch {
	case in == nil:
		e.add(1, "验证: 码 输入.%s 不是输入", v.Code)
	case !in.Sensitive || !in.Required || in.Type != "文本":
		e.add(in.Line, "输入 %s: 验证 的码要写 类型: 文本, 必填: 是, 敏感: 是(原文不落库、不进日志)", in.Name)
	default:
		used[v.Code] = true
	}
	for _, x := range a.Inputs { // 敏感的输入只写在 验证.码
		if x.Sensitive && x.Name != v.Code {
			e.add(x.Line, "输入 %s: 组合命令里 敏感 只用于 验证 的码", x.Name)
		}
	}
	cmd := a.Pattern.Command
	ref := command.InputPrefix + v.Code
	usesCode := func(expr string) bool {
		for _, tok := range strings.FieldsFunc(expr, func(r rune) bool { return strings.ContainsRune(" ()+-*,<>=", r) }) {
			if tok == ref {
				return true
			}
		}
		return false
	}
	for _, op := range cmd.Ops {
		all := append(append([]spec.ColExpr{}, op.Key...), op.Values...)
		if op.Lock != nil {
			all = append(all, *op.Lock)
		}
		bad := usesCode(op.Cond)
		for _, x := range all {
			bad = bad || usesCode(x.Expr)
		}
		if bad {
			e.add(1, "操作 %s: 不能用 %s(敏感: 原文不落库),写 验证.名字", op.Name, ref)
		}
	}
	for _, em := range cmd.Emit {
		for _, x := range em.Values {
			if usesCode(x.Expr) {
				e.add(1, "发出 %s: 不能用 %s(敏感)", em.Type, ref)
			}
		}
	}
	for _, o := range a.Outputs {
		if usesCode(o.From) {
			e.add(o.Line, "输出 %s: 不能用 %s(敏感)", o.Name, ref)
		}
	}
	types := map[string]string{"文本": "text", "整数32": "int4", "整数64": "int8"}
	return func(name string) (string, bool) {
		if name == command.MethodField {
			return "text", true
		}
		if name == command.TagField { // 验证.标签: 静态的码没有 UID
			for _, m := range v.Methods {
				if m.Kind != "sun" {
					return "", false
				}
			}
			return "text", len(v.Methods) > 0
		}
		for _, f := range v.Fields {
			if f.Name == name {
				return types[f.Type], types[f.Type] != ""
			}
		}
		return "", false
	}
}
