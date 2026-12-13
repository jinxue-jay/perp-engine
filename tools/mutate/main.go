// mutate 是变异测试：一次往实现里埋一个典型 bug（mutants.go 里的表），跑全部测试，看有没有测试失败。
// 失败了叫"抓到"；全部通过叫"活下来"，说明测试有漏洞。
//
// 在 perp-engine 目录下运行（make mutate），全部跑完大约 18 分钟（Apple M5）：
//
//	go run ./tools/mutate                 # 全部
//	go run ./tools/mutate -run '^N'       # 只跑编号匹配这个正则的
//	go run ./tools/mutate -list           # 只列出来，不跑
//
// 安全：改之前把原文件读进内存，跑完（包括 Ctrl-C）写回去，再逐字节核对；
// 要改的文件有没提交的改动时拒绝运行，免得和你手上的改动混在一起。
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"sort"
	"strings"
	"time"
)

// edit 是一处替换：old 在文件里必须正好出现一次。
type edit struct{ file, old, new string }

// mutant 是一个埋进去的 bug，可以由几处替换组成。
type mutant struct {
	id, name string
	edits    []edit
}

func main() {
	run := flag.String("run", "", "只跑编号匹配这个正则的变异")
	list := flag.Bool("list", false, "只列出变异，不跑")
	flag.Parse()
	re, err := regexp.Compile(*run)
	if err != nil {
		fail("-run 不是合法的正则：%v", err)
	}
	var todo []mutant
	for _, m := range mutants {
		if re.MatchString(m.id) {
			todo = append(todo, m)
		}
	}
	if *list {
		for _, m := range todo {
			fmt.Printf("%-4s %s\n", m.id, m.name)
		}
		return
	}
	if _, err := os.Stat("go.mod"); err != nil {
		fail("请在 perp-engine 目录下运行")
	}
	checkClean(todo)

	// 正在改的文件：Ctrl-C 时写回去
	var current map[string][]byte
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	go func() {
		<-sig
		restore(current)
		fmt.Println("\n已中断，文件已经改回去")
		os.Exit(130)
	}()

	start := time.Now()
	var survived, broken []string
	for i, m := range todo {
		orig, err := apply(m)
		if err != nil {
			broken = append(broken, m.id)
			fmt.Printf("[%d/%d] %-4s 无法埋入  %s：%v\n", i+1, len(todo), m.id, m.name, err)
			continue
		}
		current = orig
		out, testErr := goTest()
		restore(orig)
		current = nil

		switch {
		case testErr == nil:
			survived = append(survived, m.id)
			fmt.Printf("[%d/%d] %-4s 活下来  %s\n", i+1, len(todo), m.id, m.name)
		case strings.Contains(out, "[build failed]") || strings.Contains(out, "[setup failed]"):
			broken = append(broken, m.id)
			fmt.Printf("[%d/%d] %-4s 编译失败 %s（变异写错了，不算抓到）\n", i+1, len(todo), m.id, m.name)
		default:
			fmt.Printf("[%d/%d] %-4s 抓到    %s ← %s\n", i+1, len(todo), m.id, m.name, failedTests(out))
		}
	}

	fmt.Printf("\n共 %d 个，抓到 %d 个，活下来 %d 个，无法埋入或编译失败 %d 个，用时 %s\n",
		len(todo), len(todo)-len(survived)-len(broken), len(survived), len(broken), time.Since(start).Round(time.Second))
	if len(survived)+len(broken) > 0 {
		fmt.Println("活下来：", survived, "  有问题：", broken)
		os.Exit(1)
	}
}

// apply 埋入一个变异，返回被改文件的原始内容。出错时什么也不改。
func apply(m mutant) (map[string][]byte, error) {
	orig := make(map[string][]byte)
	next := make(map[string][]byte)
	for _, e := range m.edits {
		if _, ok := next[e.file]; !ok {
			b, err := os.ReadFile(e.file)
			if err != nil {
				return nil, err
			}
			orig[e.file], next[e.file] = b, b
		}
		if n := bytes.Count(next[e.file], []byte(e.old)); n != 1 {
			return nil, fmt.Errorf("%s 里要替换的文字出现了 %d 次（应该正好 1 次）", e.file, n)
		}
		next[e.file] = bytes.Replace(next[e.file], []byte(e.old), []byte(e.new), 1)
	}
	for f, b := range next {
		if err := os.WriteFile(f, b, 0o644); err != nil {
			restore(orig)
			return nil, err
		}
	}
	return orig, nil
}

// restore 把文件写回原样并逐字节核对；对不上就停下来，不再往下跑。
func restore(orig map[string][]byte) {
	for f, b := range orig {
		if err := os.WriteFile(f, b, 0o644); err != nil {
			fail("写回 %s 失败：%v（请用 git checkout -- %s 恢复）", f, err, f)
		}
		if got, err := os.ReadFile(f); err != nil || !bytes.Equal(got, b) {
			fail("%s 写回以后和原来不一样（请用 git checkout -- %s 恢复）", f, f)
		}
	}
}

func goTest() (string, error) {
	cmd := exec.Command("go", "test", "-count=1", "./...")
	cmd.Env = withoutEnv(os.Environ(), "MallocStackLogging")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// failedTests 从 go test 的输出里取出失败的测试名，最多列 3 个。
func failedTests(out string) string {
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(strings.TrimSpace(line)); len(f) >= 3 && f[0] == "---" && f[1] == "FAIL:" {
			seen[strings.SplitN(f[2], "/", 2)[0]] = true
		}
	}
	names := make([]string, 0, len(seen))
	for n := range seen {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return "（测试 panic 或超时）"
	}
	if len(names) > 3 {
		return strings.Join(names[:3], " ") + fmt.Sprintf(" 等 %d 个", len(names))
	}
	return strings.Join(names, " ")
}

// checkClean：要改的文件有没提交的改动时拒绝运行。
func checkClean(ms []mutant) {
	files := map[string]bool{}
	for _, m := range ms {
		for _, e := range m.edits {
			files[e.file] = true
		}
	}
	args := []string{"status", "--porcelain", "--"}
	for f := range files {
		args = append(args, f)
	}
	out, err := exec.Command("git", args...).Output()
	if err != nil {
		fail("git status 失败：%v", err)
	}
	if len(bytes.TrimSpace(out)) > 0 {
		fail("这些文件有没提交的改动，先提交或者撤销再跑：\n%s", out)
	}
}

func withoutEnv(env []string, key string) []string {
	out := env[:0:0]
	for _, kv := range env {
		if !strings.HasPrefix(kv, key+"=") {
			out = append(out, kv)
		}
	}
	return out
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "mutate: "+format+"\n", args...)
	os.Exit(2)
}
