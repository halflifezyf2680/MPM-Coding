# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added
- 

### Changed
- 下架 memo 的 `fact_observations` 自动写入 candidate：candidate 无审阅出口，实测数百行积压且零召回，经验记忆回归 memo 单路（避坑分类），known-facts.md 回归纯人工/脚本维护
- 修复自动绑定假项目根：启动期绑定只认 VCS 标识（.git/.svn/.hg），去掉 .mpm-data 自指与构建文件弱信号；memo 响应回显目标库路径，误绑定一次调用即暴露
- memo 写入后主动 WAL checkpoint 并限制 wal 体积（8MB），主库 mtime 与数据同步，排查不再被 WAL 遮眼
- 项目根定位重构为三层信任链（MPM_PROJECT_ROOT 显式声明 > project_config.json 锚点恢复 > cwd+VCS 兜底）：猜测归零，退役向下扫描与多环境变量拼凑；锚点一致性校验防 clone 携带跨机器错绑；绑定三要素（来源/根/库路径）进启动日志，system_hook 写库响应回显目标库
- 索引类工具（code_search / project_map / flow_trace / code_impact）统一入口守卫：项目未绑定、索引库缺失、后台构建未完成或失败时直接拦截并提示 `initialize_project`，不再在工具内部静默重建
- `initialize_project` 的 `force_full_index` 改为真正的全量重建：此前只绕过大仓库抽样策略，未变文件照常跳过，陈旧的调用边修不掉
- 每次索引收尾重连调用边：清空目标已不存在的边和跨语言族的误连边后在语言族内重连；此前按裸名字跨语言连边且永不重检，被调符号改名或删除后会留下悬空边
- 同名函数的调用边按“同文件 → 同目录 → 最先索引”解析：此前一律连到最先索引的那个同名符号，与调用方是否同包无关
- `scope` 改为真正的结果过滤：`code_search` / `flow_trace` 只返回目录内的符号与调用关系；此前在符号模式下无效，且每次调用都会重做该目录的索引
- `flow_trace` / `code_impact` 不再按裸名字回退连边，也不再因个别悬空调用边整次失败：此前会把调用连到别的语言里的同名符号，坏边则直接报 `exit status 1`；索引器的报错原因现随错误一并返回
- `code_impact` 定位目标符号不再回退：文件路径里没有该符号、名字大小写不同或只是前缀时，如实报找不到并返回定义位置或相近符号；此前会换成别的符号来分析，而输出标题仍是传入的名字
- `code_impact` / `flow_trace` 遇到同名符号时写明实际分析的是哪一处，并列出其余定义的位置
- `initialize_project` 重复调用不再泄漏文件监听器，也不再覆盖已有的 `visualize_history.py`；返回信息如实说明索引尚未就绪

### Removed
- 下架 `task_chain` 工具：长任务规划与验收由客户端 goal 模式承担；启动时自动清理旧库遗留的 `task_chains` / `task_chain_events` / `tasks` 表
- `system_hook` 移除 `task_id` 参数、可选参数不再必填：任务概念已随 `task_chain` 下架

### Fixed
- 文件监听的防抖回调自锁：变更文件名单从未下发给增量索引，改完代码后索引只靠 5 分钟新鲜度窗口兜底，自锁后监听器也停不掉
- 文件监听漏滤 `.mpm-data` 目录自身的变更事件：索引库每次查询都会改动该目录、不停重置防抖，真正的代码变更发不出去

---

## [1.0.0] - YYYY-MM-DD

### Added
- Initial release
- AST-based code navigation
- Impact and flow analysis
- Task chain orchestration
- Memo/recall memory layer

[Unreleased]: ../../compare/HEAD..main
[1.0.0]: ../../releases/tag/v1.0.0
