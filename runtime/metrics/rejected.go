package metrics

import (
	"fmt"
	"io"
	"sort"
	"sync"
)

// 被拒绝的请求: 在处理器之前就被拒绝的(认证失败、级别不够、请求过大、限流 …)。这些请求不经过 Connect 的拦截器,
// 不在 rpc_requests_total 里;不单独计数的话,撞库、客户端的凭证大面积失效在服务器上看不见。
//
//	rpc_rejected_total{procedure,code,reason}
//
// procedure = 登记过的接口(不认识的路径归成一类,见 server 的入口);code = Connect 的错误码;reason = 原因码
// (认证器的 actor.Reject、运行库自己的 REQUEST_TOO_LARGE …)。

// MaxRejectReasons: 不同的原因码最多记这么多个,再多的记成 OTHER(原因码来自认证器: 不让标签无限增加)。
const MaxRejectReasons = 32

// ReasonOther: 超过 MaxRejectReasons 之后的原因码。
const ReasonOther = "OTHER"

var (
	rejMu      sync.Mutex
	rejected   = map[[3]string]uint64{} // {procedure, code, reason}
	rejReasons = map[string]bool{}
)

// Rejected: 一个请求在处理器之前被拒绝了。运行库的入口调用;手写的服务自己拒绝请求时(例: 自己的限流)也可以调用,
// 让它和别的拒绝出现在同一个指标里。procedure 用登记的接口名(不要用请求的原始路径: 标签会无限增加)。
func Rejected(procedure, code, reason string) {
	rejMu.Lock()
	defer rejMu.Unlock()
	if !rejReasons[reason] {
		if len(rejReasons) >= MaxRejectReasons {
			reason = ReasonOther
		} else {
			rejReasons[reason] = true
		}
	}
	rejected[[3]string{procedure, code, reason}]++
}

// WriteRejected: rpc_rejected_total(没有拒绝过也输出 HELP / TYPE: 告警规则不会因为指标不存在而没有数据)。
func WriteRejected(w io.Writer) {
	rejMu.Lock()
	defer rejMu.Unlock()
	fmt.Fprintln(w, "# HELP rpc_rejected_total Requests rejected before the handler (authentication, access level, request size, rate limit) by procedure, Connect error code and reason code.")
	fmt.Fprintln(w, "# TYPE rpc_rejected_total counter")
	keys := make([][3]string, 0, len(rejected))
	for k := range rejected {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		return a[0]+"\x00"+a[1]+"\x00"+a[2] < b[0]+"\x00"+b[1]+"\x00"+b[2]
	})
	for _, k := range keys {
		fmt.Fprintf(w, "rpc_rejected_total{procedure=%q,code=%q,reason=%q} %d\n", k[0], k[1], k[2], rejected[k])
	}
}

// ResetRejected: 清零(测试用)。
func ResetRejected() {
	rejMu.Lock()
	defer rejMu.Unlock()
	rejected, rejReasons = map[[3]string]uint64{}, map[string]bool{}
}
