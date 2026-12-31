# cnb-sync

用于 `CNB` 平台的 WebDAV 备份和恢复工具，支持归档加密、远程归档列表、完整替换恢复和合并覆盖恢复。

## 安装

```bash
bash <(curl -fsSL https://raw.githubusercontent.com/SpiralTower/cnb-sync/main/install.sh)
```

## 配置

首次运行 `cnb-sync --config=<profiles|settings>` 会写入 `/root/.cnb-sync/cnb-sync-conf.conf`。

```yaml
language: zh-CN
webdav:
  base_url: https://example.com/dav
  username: user
  password: secret
  auth: basic
  remote_root: /backup
  insecure_skip_verify: false
  ca_file: ""
storage:
  temp_dir: /opt/cnb-sync
archive:
  password: default-password
upload:
  part_size_mib: 256
  concurrency: 4
  retries: 3
profiles:
  - name: app
    source_dirs:
      - /var/www/app
      - /etc/app
    restore_mode: ask
    restore_overrides:
      - path: /var/www/app/config
        mode: keep
      - path: /var/www/app/uploads
        mode: replace
    remote_dir: /app
    password: ""
    multipart_upload: true
```
`source_dirs` 是上传源目录列表，也是恢复目标目录列表。可为一个或者多个目录，每个备份项至少需要一个源目录；目录必须是不为 `/` 的绝对路径，不能是符号链接，彼此不能相同、包含或被包含。`storage.temp_dir` 不能是 `/`，也不能位于任何源目录内。

`profiles[].restore_mode` 可为 `replace`、`merge`、`keep` 或 `ask`，缺失时按 `ask` 处理。`keep` 只恢复缺失条目，并保留当前目标主机中已有的文件、目录、符号链接和类型冲突。`profiles[].restore_overrides` 的路径必须是某个源目录内部的绝对路径，模式只能为 `replace`、`merge` 或 `keep`。在恢复时，更具体的路径规则优先，同一路径规范化后不能重复。`profiles[].password` 非空时覆盖全局 `archive.password`。

启用 `profiles[].multipart_upload` 后，完整 `.age` 文件会切成 `part_size_mib` 大小的分片并发上传以提高上传速度。未启用时继续使用单个文件上传。

分片归档在远端使用以下布局，

```text
<category>/
  <archive>.manifest.json
  <archive>.upload.json
  <archive>.parts/<set-id>/part-000000
```

下载时会校验每个分片和完整归档的 SHA-256，通过后才进入恢复流程；缺少或损坏分片不会修改恢复目标。

## 命令

```bash
cnb-sync
cnb-sync --upload [profile] [--yes]
cnb-sync --resume [profile]
cnb-sync --list [profile]
cnb-sync --download [profile] [--merge] [--yes]
cnb-sync --config=profiles
cnb-sync --config=settings
cnb-sync --update
cnb-sync --help
cnb-sync --version
```

`--merge` 只能与 `--download` 一起使用。`--yes` 跳过覆盖、归档选择和恢复方式确认；下载时直接选择最新归档。`--yes --merge` 直接执行合并恢复，`--yes` 未指定 `--merge` 时使用配置中的非 `ask` 恢复方式，否则完整替换。远端同名上传归档已存在时，`--yes` 模式拒绝覆盖。非交互环境省略 profile 时会报错。

`--resume` 只用于启用了分片上传的备份项。它选择本地最新的该备份项加密归档；若远端最终 manifest 已存在则报告完成，否则校验本地完整哈希并跳过远端大小匹配的分片，继续上传剩余分片。`--upload` 始终创建新备份，不会续传旧归档。

## 恢复行为

恢复会先校验清单、预检所有目标并完整解包验证归档，之后才开始修改目标。`replace` 对每个目标目录完整替换，删除归档外条目；`merge` 对每个目标递归合并，保留未涉及的归档外条目，类型冲突路径整体替换；`keep` 递归补充缺失条目，不修改现有条目。`restore_overrides` 在基础恢复模式选定后按路径生效。

`replace` 遇到目标内嵌套挂载点会在移动内容前失败；`merge` 允许保留未涉及的嵌套挂载点，但归档路径触及该挂载点或其祖先/子路径时会提前失败。恢复会保留归档内的权限、修改时间和安全相对符号链接，不会跟随目标中的符号链接写出目标目录。
