# Lab 1 · COW 目录树与防逃逸路径解析

## 你要实现的能力

给 AgentFS 造出两块地基能力（对应真实代码 `pkg/core/tree.go`、`pkg/core/path.go` 的简化版）：

1. **不可变目录树（COW）**：每次修改返回新树，旧树和旧 `*Entry` 完全不变；只复制路径上经过的目录节点，兄弟子树共享。它撑起快照、回滚、克隆。
2. **防逃逸的虚拟路径解析**：`..` 在根截断，绝对软链接目标从工作区根重新开始，软链接展开超过 40 次报错；任何路径都出不了工作区。

## 只改这两个文件

- `tree.go`：`(*Tree).WithEntry`、`(*Tree).WithoutEntry`、`MutateParent`
- `path.go`：`NormPath`、`ResolvePath`

不要改 `*_test.go`（裁判），不要改 `pkg/`。

## 三个检查点

在 Git Bash 下（Windows）：

```bash
cd "C:/Users/123/Desktop/自学/agent_fs/agentfs/exercises/lab01"
export PATH="/c/Users/123/AppData/Local/Temp/go-toolchain-win/go/bin:$PATH"

# 检查点 A：不可变树（WithEntry / WithoutEntry）
go test -count=1 -run 'TestWithEntryCOW|TestWithoutEntryCOW' ./...

# 检查点 B：COW 路径复制（MutateParent）
go test -count=1 -run 'TestMutateParent|TestCOWConcurrent' ./...

# 检查点 C：路径安全（NormPath / ResolvePath）
go test -count=1 -run 'TestNormPath|TestResolvePath' ./...

# 终点：全部测试 + 竞态检测 + 故事演示 + benchmark
go test -count=1 -race ./...
go run ./cmd/demo
go test -run '^$' -bench=. -benchmem ./...
```

## 故事演示 `go run ./cmd/demo`

用你写的 5 个函数演一遍：建工作区 → 拍快照 v1 → 改 `src/main.go` 得到 v2 → 验证 `docs` 子树被复用、`src` 被复制 → 删除文件得到 v3 且 v1/v2 不受影响 → 用 `../` 和软链接尝试逃逸全部被拦。没实现完时它会打印「✗ 还有函数没实现」后退出，这是预期的。

三级提示（L1 方向 / L2 伪代码与坑 / L3 参考实现）在教程网页 `#/lab01` 里，先自己写，卡住再看。
