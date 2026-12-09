// 授权目录的持久化与「crush 起来后重新 claim」。
//
// 【为什么这块必须在 Go 里，不在 cmd/main 里】
// crush server 的工作区是「客户端持有的 claim」：谁 claim 谁负责，客户端一断
// 就释放，进程重启后注册表是空的。要恢复就得有**人**在每次 crush 起来之后
// 把它重新 claim 一遍。
//
// 早先这件事由 cmd/common 的 `hook_claim_workspace` 做，但它只知道一个路径
// （${SHARE_WS}，即应用自己的 workspace 共享目录）。用户后来添加的目录没有
// 任何地方记住，crush 一重启就无声消失——用户看到的是「我授权的目录怎么没
// 了」。而「哪些目录被授权过」是业务状态，本来就该跟 state.json 待在一起，
// 不该由一段 shell 用 sed 去猜。
//
// 所以分工改成：
//   - cmd/main：只负责把进程拉起来/停掉，**不再 claim**；
//   - ccrush：自己持有授权清单，自己负责在 crush 可用后逐条重新 claim。
//
// 这也顺带回到「pid/进程身份只在 cmd/common」那条规则的本意：进程控制归
// 脚本，业务状态归 Go。
package main

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// rememberAuthorizedDir 把 path 记进授权清单（幂等，已存在就不动）。
//
// 只维护清单，不碰 crush——claim 由调用方做，因为调用点已经拿到上下文。
func (a *app) rememberAuthorizedDir(path string) {
	path = filepath.Clean(strings.TrimSpace(path))
	if path == "" || !filepath.IsAbs(path) {
		return
	}
	a.mu.Lock()
	for _, have := range a.state.AuthorizedDirs {
		if filepath.Clean(have) == path {
			a.mu.Unlock()
			return
		}
	}
	a.state.AuthorizedDirs = append(a.state.AuthorizedDirs, path)
	sort.Strings(a.state.AuthorizedDirs)
	a.mu.Unlock()
	a.saveState()
}

// forgetAuthorizedDir 从授权清单里去掉 path（撤销授权时调用）。
//
// 返回是否真的删掉了一条，便于调用方决定要不要落盘。
func (a *app) forgetAuthorizedDir(path string) bool {
	path = filepath.Clean(strings.TrimSpace(path))
	a.mu.Lock()
	defer a.mu.Unlock()
	kept := make([]string, 0, len(a.state.AuthorizedDirs))
	removed := false
	for _, have := range a.state.AuthorizedDirs {
		if filepath.Clean(have) == path {
			removed = true
			continue
		}
		kept = append(kept, have)
	}
	if removed {
		a.state.AuthorizedDirs = kept
	}
	return removed
}

// authorizedDirs 返回授权清单的副本（含 -workspace 指定的默认目录）。
//
// -workspace 是启动参数，代表「这个部署默认用哪个目录」，它一定应该被
// claim，否则全新安装后连一个工作区都没有，界面直接空白。把它并进清单里
// 只影响 re-claim，不会写进用户可见的授权列表（那由 crush 实际返回的
// workspace 列表决定）。
func (a *app) authorizedDirs() []string {
	a.mu.Lock()
	out := make([]string, 0, len(a.state.AuthorizedDirs)+1)
	if p := strings.TrimSpace(a.preferPath); p != "" {
		out = append(out, filepath.Clean(p))
	}
	for _, p := range a.state.AuthorizedDirs {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, filepath.Clean(p))
		}
	}
	a.mu.Unlock()

	// 去重，保持首次出现的顺序（preferPath 在前）。
	seen := make(map[string]bool, len(out))
	uniq := out[:0]
	for _, p := range out {
		if seen[p] {
			continue
		}
		seen[p] = true
		uniq = append(uniq, p)
	}
	return uniq
}

// reclaimWorkspaces 把授权清单里的目录逐个 claim 回来。
//
// 幂等：crush 对同一个 path 重复 claim 返回同一个 workspace id，所以启动、
// 重载、以及兜底轮询都可以无脑调用。
//
// 跳过不存在的目录而不算失败：用户可能从飞牛或 SSH 里删掉了一个目录，那种
// 情况下不该让整次启动"失败"，也不该把这条记录悄悄删掉（目录可能只是暂时
// 没挂载——比如外接盘没插）。只记日志，等它回来。
func (a *app) reclaimWorkspaces(ctx context.Context) int {
	dirs := a.authorizedDirs()
	if len(dirs) == 0 {
		return 0
	}
	claimed, missing, failed := 0, 0, 0
	for _, path := range dirs {
		if st, err := os.Stat(path); err != nil || !st.IsDir() {
			missing++
			log.Printf("re-claim 跳过（目录不存在或不可访问）：%s", path)
			continue
		}
		if _, err := a.crush.CreateWorkspace(ctx, path, claimClientID); err != nil {
			failed++
			log.Printf("re-claim 失败：%s: %v", path, err)
			continue
		}
		claimed++
	}
	log.Printf("re-claim 完成：成功 %d，跳过 %d，失败 %d（共 %d 个授权目录）", claimed, missing, failed, len(dirs))
	return claimed
}

// 说明：这里**故意没有定时轮询**。
//
// 早先有个 loopReclaim 每 30 秒把整份清单重新 claim 一遍，用来盖住两种边角：
// crush 崩溃被看护逻辑拉起、用户绕过本应用重启了 crush。代价是它把
// 「一次性的启动动作」变成了「永不停止的后台写」，日志里每 30 秒刷一行
// re-claim 完成，既掩盖了真正的问题，也让排查噪音盖过信号。
//
// 现在改成「按需协商」：crush 的工作区注册表空了，ccrush 在真正需要它的
// 那一刻（读工作区列表、用户添加目录、用户手动重载 crush）补一次即可。
// 幂等仍然成立，重复调用安全，只是不再有无人触发的空转。
