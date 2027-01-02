package txn

import (
	"context"
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Window(G7 的 乱序): SQL 的判定和直接按定义算的(用过的计数的集合)在随机的顺序上一样;并发同一个计数只有一次。
func TestWindow(t *testing.T) {
	win := func(k string, n int64, size int) Op {
		return Op{Kind: Window, Table: "txn_window", Conflict: []string{"k"}, Limit: size, Unmet: "USED",
			Values: []Col{{Name: "k", Value: k}, {Name: "counter", Value: n}, {Name: "at", Value: time.Unix(n, 0)}}}
	}
	for name, bad := range map[string]Op{
		"limit 0":    win("a", 1, 0),
		"limit 33":   win("a", 1, 33),
		"no reason":  {Kind: Window, Table: "t", Conflict: []string{"k"}, Limit: 3, Values: []Col{{Name: "k", Value: 1}, {Name: "counter", Value: 1}}},
		"no counter": {Kind: Window, Table: "t", Conflict: []string{"k"}, Limit: 3, Unmet: "X", Values: []Col{{Name: "k", Value: 1}}},
	} {
		if _, _, err := Build(bad); err == nil {
			t.Errorf("%s: Build should fail", name)
		}
	}
	url := testDB(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	for _, q := range []string{`DROP TABLE IF EXISTS txn_window`, `CREATE TABLE txn_window (k text PRIMARY KEY, counter bigint NOT NULL, seen bigint NOT NULL CHECK (seen > 0), at timestamptz NOT NULL)`} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	defer func() { _, _ = pool.Exec(ctx, `DROP TABLE txn_window`) }()
	e := New(pool)
	rnd := rand.New(rand.NewSource(7))
	for _, size := range []int{2, 5, 32} {
		used, top, passed := map[int64]bool{}, int64(-1), 0
		k := fmt.Sprint("r", size)
		for i := 0; i < 400; i++ {
			n := max(0, top-int64(size)-2+int64(rnd.Intn(size+6)))
			if rnd.Intn(40) == 0 {
				n = top + int64(size) + int64(rnd.Intn(3)) - 1 // 跳过整个窗口
			}
			n = max(0, n)
			want := !used[n] && n > top-int64(size)
			err := e.Run(ctx, win(k, n, size))
			if (err == nil) != want || err != nil && ReasonOf(err) != Unmet {
				t.Fatalf("size %d: counter %d after top %d: err = %v, want ok = %v", size, n, top, err, want)
			}
			if want {
				used[n], top, passed = true, max(top, n), passed+1
			}
		}
		if passed < 50 {
			t.Errorf("size %d: only %d passed", size, passed)
		}
	}
	for _, n := range []int64{100, 90} { // 第一次(新建)、晚到的(更新)
		var wg sync.WaitGroup
		var ok atomic.Int32
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := e.Run(ctx, win("c", n, 32)); err == nil {
					ok.Add(1)
				} else if ReasonOf(err) != Unmet {
					t.Errorf("concurrent: %v", err)
				}
			}()
		}
		wg.Wait()
		if ok.Load() != 1 {
			t.Errorf("counter %d: %d passed, want 1", n, ok.Load())
		}
	}
	if err := e.Run(ctx, win("c", 95, 32), Op{Kind: CheckRow, Table: "txn_window", Key: []Col{{Name: "k", Value: "none"}}, NotFound: "x"}); ReasonOf(err) != NotFound {
		t.Fatalf("later op fails: %v", err)
	}
	if err := e.Run(ctx, win("c", 95, 32)); err != nil { // 后面的操作失败 = 没有用掉
		t.Errorf("after rollback: %v", err)
	}
}
