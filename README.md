# cnb-sync

用于 `CNB` 平台的 WebDAV 备份和恢复工具，支持归档加密、增量上传、增量恢复、远程目录列表。

## 安装

```bash
bash <(curl -fsSL https://raw.githubusercontent.com/SpiralTower/cnb-sync/main/install.sh)
```

## 配置

首次运行 `cnb-sync --config` 会写入 `/root/.cnb-sync/cnb-sync-conf.conf`。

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
profiles:
  - name: app
    source_dir: /var/www/app
    remote_dir: /app
    password: ""
```
须注意：
`profiles[].password` 非空时覆盖全局 `archive.password`。`source_dir` 是上传源目录，也是恢复目标目录。
`storage.temp_dir` 不能是 `/`，也不能与任何上传的 `source_dir` 相同或位于其内部。

## 命令

```bash
cnb-sync
cnb-sync --upload [profile] [--yes]
cnb-sync --list [profile]
cnb-sync --download [profile] [--yes]
cnb-sync --config
cnb-sync --help
cnb-sync --version
```

`--yes` 跳过配置、覆盖和归档选择确认；下载时直接选择最新归档。远端同名上传归档已存在时，`--yes` 模式拒绝覆盖。非交互环境省略 profile 时会报错。

## 恢复行为

下载流程只把加密文件写入 `storage.temp_dir`。解压候选目录位于目标父目录中；完整校验 age、gzip、tar、路径和符号链接后，才整体替换目标目录。恢复会删除目标中不在归档里的文件，并保留归档内的权限、修改时间和安全相对符号链接。恢复失败时旧目录会回滚。
