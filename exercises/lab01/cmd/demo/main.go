// Command demo tells the story of Lab 1 in plain output: an immutable tree
// where old versions stay intact while new versions are created, and a path
// resolver that can never escape the workspace.
//
// Run it after implementing (some of) the TODO functions:
//
//	go run ./cmd/demo
package main

import (
	"errors"
	"fmt"
	"os"
	"strings"

	lab "agentfs/exercises/lab01"
)

const now = int64(1700000000)

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func splitParent(canonical string) (dirParts []string, name string) {
	parts := strings.Split(canonical, "/")
	if len(parts) == 1 {
		return nil, parts[0]
	}
	return parts[:len(parts)-1], parts[len(parts)-1]
}

// write resolves rel like the real core does (NormPath -> ResolvePath ->
// MutateParent) and returns a new root with the file entry replaced.
func write(root *lab.Tree, rel, contentHash string) *lab.Tree {
	p, err := lab.NormPath(rel)
	must(err)
	canonical, _, err := lab.ResolvePath(root, p, true)
	must(err)
	dirParts, name := splitParent(canonical)
	newRoot, err := lab.MutateParent(root, dirParts, now, true, func(dir *lab.Tree) (*lab.Tree, error) {
		return dir.WithEntry(name, &lab.Entry{
			Name: name, Type: lab.TypeFile, Mode: 0o644, Mtime: now,
			Size: int64(len(contentHash)), ContentHash: contentHash,
		}), nil
	})
	must(err)
	return newRoot
}

func printTree(t *lab.Tree, indent string) {
	for _, name := range t.Names() {
		e, _ := t.Lookup(name)
		switch e.Type {
		case lab.TypeDir:
			fmt.Printf("%s%s/\n", indent, name)
			if e.Dir != nil {
				printTree(e.Dir, indent+"  ")
			}
		case lab.TypeSymlink:
			fmt.Printf("%s%s -> %s\n", indent, name, e.LinkTarget)
		default:
			fmt.Printf("%s%s  (内容=%s)\n", indent, name, e.ContentHash)
		}
	}
}

func entry(t *lab.Tree, rel string) *lab.Entry {
	_, e, err := lab.ResolvePath(t, rel, true)
	must(err)
	return e
}

func main() {
	defer func() {
		if r := recover(); r != nil {
			fmt.Println("✗ 还有函数没实现（或实现里 panic 了）：", r)
			fmt.Println("  先跑 go test -count=1 ./... 看哪个测试失败；每实现一个函数就再跑一次本 demo。")
			os.Exit(1)
		}
	}()

	fmt.Println("== AgentFS Lab 1 故事演示：版本共享 + 路径安全 ==")

	// ---- 1. 建一个工作区 ----
	root := lab.NewTree()
	root = write(root, "README.md", "readme-v1")
	root = write(root, "src/main.go", "main-v1")
	root = write(root, "docs/guide.md", "guide-v1")

	v1 := root // 快照：只记住旧根指针，不复制任何东西
	fmt.Println("\n[1] 版本 v1 的目录树：")
	printTree(v1, "    ")

	// ---- 2. 修改 src/main.go，得到 v2 ----
	v2 := write(v1, "src/main.go", "main-v2")
	fmt.Println("\n[2] 修改 src/main.go 后得到 v2：")
	printTree(v2, "    ")

	// ---- 3. 比较 v1 和 v2 共享了什么 ----
	docsV1 := entry(v1, "docs")
	docsV2 := entry(v2, "docs")
	srcV1 := entry(v1, "src")
	srcV2 := entry(v2, "src")
	fmt.Println("\n[3] v1 与 v2 的共享情况（COW 是否生效）：")
	fmt.Printf("    docs 子树被复用（同一个 *Entry 指针）：%v\n", docsV1 == docsV2)
	fmt.Printf("    src  目录被复制（新的 *Entry 指针）：  %v\n", srcV1 != srcV2)
	fmt.Printf("    v1 的 src/main.go 内容仍是：          %s\n", entry(v1, "src/main.go").ContentHash)
	fmt.Printf("    v2 的 src/main.go 内容已是：          %s\n", entry(v2, "src/main.go").ContentHash)

	// ---- 4. 在 v2 里删除 src/main.go，得到 v3 ----
	v3, err := lab.MutateParent(v2, []string{"src"}, now, false, func(dir *lab.Tree) (*lab.Tree, error) {
		return dir.WithoutEntry("main.go"), nil
	})
	must(err)
	fmt.Println("\n[4] 在 v2 里删除 src/main.go 得到 v3：")
	_, e3, _ := lab.ResolvePath(v3, "src/main.go", true)
	fmt.Printf("    v3 里 src/main.go 存在？               %v\n", e3 != nil)
	fmt.Printf("    v1 里 src/main.go 还在？               %v（内容 %s）\n", entry(v1, "src/main.go") != nil, entry(v1, "src/main.go").ContentHash)
	fmt.Printf("    v2 里 src/main.go 还在？               %v（内容 %s）\n", entry(v2, "src/main.go") != nil, entry(v2, "src/main.go").ContentHash)

	// ---- 5. 路径安全：.. 逃逸与软链接 ----
	fmt.Println("\n[5] 路径安全（门禁）：")

	_, err = lab.NormPath("../secret.txt")
	fmt.Printf("    NormPath(\"../secret.txt\") 被拒绝？     %v（%v）\n", errors.Is(err, lab.ErrInvalidPath), err)

	clean, err := lab.NormPath("///docs//./guide.md")
	must(err)
	fmt.Printf("    NormPath(\"///docs//./guide.md\") =        %q\n", clean)

	// 在工作区内建一个 etc/passwd（内容只属于工作区），再放一个绝对软链接指向 /etc/passwd
	safe := write(v3, "etc/passwd", "workspace-only")
	safe = safe.WithEntry("passwd-link", &lab.Entry{
		Name: "passwd-link", Type: lab.TypeSymlink, Mode: 0o777, Mtime: now, LinkTarget: "/etc/passwd",
	})

	canon, got, err := lab.ResolvePath(safe, "passwd-link", true)
	must(err)
	fmt.Printf("    passwd-link -> /etc/passwd 解析为：    %q（内容 %s）\n", canon, got.ContentHash)
	fmt.Println("      → 绝对目标从工作区根重新开始，读到的只是工作区自己的 etc/passwd，不是宿主机文件")

	canon, got, err = lab.ResolvePath(safe, "../../../../etc/passwd", true)
	must(err)
	fmt.Printf("    ../../../../etc/passwd 解析为：        %q（内容 %s）\n", canon, got.ContentHash)
	fmt.Println("      → .. 在根目录被截断，同样出不了工作区")

	// 软链接循环会被 40 次上限拦住
	looped := safe.WithEntry("loop-a", &lab.Entry{Name: "loop-a", Type: lab.TypeSymlink, LinkTarget: "loop-b"})
	looped = looped.WithEntry("loop-b", &lab.Entry{Name: "loop-b", Type: lab.TypeSymlink, LinkTarget: "loop-a"})
	_, _, err = lab.ResolvePath(looped, "loop-a", true)
	fmt.Printf("    软链接循环 loop-a -> loop-b -> loop-a： %v（%v）\n", errors.Is(err, lab.ErrTooManySymlinks), err)

	fmt.Println("\n== 小结 ==")
	fmt.Println("你写的 5 个函数撑起了两件事：")
	fmt.Println("  ① 旧版本永远不被修改（WithEntry / WithoutEntry / MutateParent）→ 快照、回滚、克隆的地基")
	fmt.Println("  ② 任何路径都出不了工作区（NormPath / ResolvePath）→ 安全边界的地基")
}
