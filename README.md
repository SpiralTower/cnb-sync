# cnb-sync

用于 `CNB` 平台的 WebDAV 备份和恢复工具，支持归档加密、远程归档列表、完整替换恢复和合并覆盖恢复。

## 安装

```bash
bash <(curl -fsSL https://raw.githubusercontent.com/SpiralTower/cnb-sync/main/install.sh)
```

## 配置

首次运行 `cnb-sync --config` 会写入 `/root/.cnb-sync/cnb-sync-conf.conf`。

```yaml
language: zh-CN
restore_mode: ask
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
profiles:
  - name: app
    source_dir: /var/www/app
    remote_dir: /app
    password: ""
```
须注意：
`profiles[].password` 非空时覆盖全局 `archive.password`。`source_dir` 是上传源目录，也是恢复目标目录。
`storage.temp_dir` 不能是 `/`，也不能与任何上传的 `source_dir` 相同或位于其内部。
`restore_mode` 可为 `replace`、`merge` 或 `ask`。缺失或为 `ask` 时，交互式下载会选择恢复方式。

## 命令

```bash
cnb-sync
cnb-sync --upload [profile] [--yes]
cnb-sync --list [profile]
cnb-sync --download [profile] [--merge] [--yes]
cnb-sync --config
cnb-sync --help
cnb-sync --version
```

`--merge` 只能与 `--download` 一起使用。`--yes` 跳过覆盖、归档选择和恢复方式确认；下载时直接选择最新归档。`--yes --merge` 直接执行合并恢复，`--yes` 未指定 `--merge` 时使用配置中的非 `ask` 恢复方式，否则完整替换。远端同名上传归档已存在时，`--yes` 模式拒绝覆盖。非交互环境省略 profile 时会报错。

## 恢复行为

完整替换会删除目标中所有归档外条目。普通目录先在目标父目录中建立候选目录，完整校验 age、gzip、tar、路径和符号链接后，通过目录重命名原子替换目标。

合并覆盖用归档中的文件、符号链接或目录替换同路径的其他类型，目录与目录递归合并；未涉及的归档外目标路径保持不变，但类型冲突路径会被整体替换，例如归档文件替换目标目录时，该目录原有子项也会被删除。合并成功后逐项输出新增、覆盖和合并的目标相对路径，失效事务不会输出成功条目。

当目标本身是挂载点时，恢复不重命名挂载点，而是在目标内使用 `.cnb-sync-txn-*` 暂存区和备份区换入顶层内容，因此挂载点根 inode 保持不变。恢复失败时，新条目移回暂存区、备份条目恢复原路径，并还原被修改的目录元数据。`.cnb-sync-txn-*` 是保留路径，归档不能包含该前缀。

完整替换遇到目标内嵌套挂载点会在移动内容前失败；合并模式允许保留未涉及的嵌套挂载点，但归档路径触及该挂载点或其祖先/子路径时会提前失败。恢复会保留归档内的权限、修改时间和安全相对符号链接，不会跟随目标中的符号链接写出目标目录。
