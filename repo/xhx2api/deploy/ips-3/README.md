# xhx2api · ips-3 运维说明

公网入口：**https://xhx2api.1task.cn** 　面板：https://xhx2api.1task.cn/panel/
本机回环：`127.0.0.1:39026`（host 网络，无端口映射）　源：github.com/rsfree/xhx2api

> 2026-12-15 从 ai-prod（210.121.44.245）迁到 ips-3（103.207.68.201）：
> 为了**按账号对齐本机 32 个公网 IP 的出口**（`upstream.egress.mode=local`，
> 与同机 todayai2api/phanthy2api 同款）。ai-prod 旧实例已停、资产留作回滚参考。

## 目录

```
/opt/xhx2api/
├── docker-compose.yml     # 镜像部署声明（network_mode: host）
├── .env                   # XHX2API_IMAGE_TAG=sha-<提交>
├── conf/
│   └── config.json        # 生产配置（含 api_key，600，属主 10001）—— 目录挂载，不挂单文件
├── auths/                 # 账号凭证（JWT/refresh，700，属主 10001）
├── data/                  # 池状态 + egress 绑定 + 用量 + 请求日志 + 模型目录缓存
│   └── images/            # 生成的图（默认返回 url 后每张都落盘，600/属主 10001）
└── nginx/                 # 站点配置与签发脚本（真源在仓库 deploy/ips-3/nginx/）
```

> 🔴 配置是 `./conf:/app/conf` **目录挂载** + `-config /app/conf/config.json`，
> 不是单文件挂载。原因：面板保存用「写 `config.json.tmp` → `rename` 覆盖」，
> `rename` 的目标若是 bind mount 的 mountpoint，内核返回 `EBUSY`，保存必失败。

## 出口：本地多 IP（按账号均匀绑定）

ips-3 把 32 个公网 IP 绑在 `wan` 网卡上。`conf/config.json` 的配置：

```json
"upstream": {
  "proxy": { "enabled": false, "scope": "points", "template": "" },
  "egress": {
    "mode": "local",
    "local_ips": ["38.175.194.7", "…共 32 个，取自 ips-3 网卡上的公网 IP…"],
    "identity_source": "uid"
  }
}
```

- 每个账号固定绑一个本机 IP（`net.Dialer.LocalAddr`），**按最少负载均匀分配**
  （已有绑定粘性保留；新号填空槽；删号回收后按最小差重平衡）；
- 绑定表落盘在 `data/egress.json`，重启后同一账号仍是同一出口；
- `egress` 生效时**优先于 proxy** 且不分 scope（所有带账号的出站都走绑定 IP）；
- 必须 `network_mode: host`：bridge 网络下容器只有 veth，绑不上宿主机公网 IP；
- 日志逐账号打印 `[egress] 账号=… 来源=local:<IP> 出口=<IP>`。

验证（应看到每个账号各占不同 IP、且 IP 属于本机）：

```bash
docker logs xhx2api 2>&1 | grep '\[egress\]' | tail -20
python3 - <<'EOF'
import json
st = json.load(open('/opt/xhx2api/data/egress.json'))
from collections import Counter
c = Counter(st['assign'].values())
print(len(st['assign']), '个账号 ->', len(c), '个出口 IP:', dict(c))
EOF
# 抽查某账号出口（要带 uid 的日志/面板）：
curl -s -H "Authorization: Bearer $(python3 -c "import json;print(json.load(open('/opt/xhx2api/conf/config.json'))['api_key'])")" \
  http://127.0.0.1:39026/panel/api/overview | python3 -m json.tool | head
```

改 IP 池或改模式在面板「配置 → 上游」即可（`upstream.egress.mode` / `local_ips`），
保存即热生效（池变化会清空旧 transport 并重新均匀分配）。

> 换 IP 清单：先 `ip -4 addr show wan` 确认本机实际地址，再更新 `local_ips`；
> IP 列表里不存在的地址拨号会失败（按 gateway 回落直连，不罚号），所以宁可先核对。

## 日常操作

```bash
cd /opt/xhx2api

docker compose ps                    # 状态（应 Up (healthy)）
docker logs --tail 50 xhx2api        # 日志
curl -s http://127.0.0.1:39026/healthz   # 存活（恒 200）

docker compose restart xhx2api       # 重启（会先落盘池状态）
docker compose pull && docker compose up -d   # 拉新镜像并换
```

## 升级（CI 出镜像后）

镜像由仓库的 `docker` workflow 在 push main 时构建，tag 为
`main` / `latest` / `sha-<7位>`。**回滚靠 sha tag，不靠 latest**：

```bash
cd /opt/xhx2api
# 1) 看有哪些版本
T=$(curl -s "https://ghcr.io/token?scope=repository:rsfree/xhx2api:pull&service=ghcr.io" \
    | python3 -c "import sys,json;print(json.load(sys.stdin)['token'])")
curl -s -H "Authorization: Bearer $T" https://ghcr.io/v2/rsfree/xhx2api/tags/list

# 2) 钉住某个提交（把 .env 里那行改掉）
sed -i 's/^XHX2API_IMAGE_TAG=.*/XHX2API_IMAGE_TAG=sha-02d21d1/' .env
docker compose pull && docker compose up -d
```

版本号会体现在面板顶部与侧栏（镜像构建时注入 `VERSION`）：release 打完 tag 后会 dispatch 一次 tag 构建，`sha-<提交>` 镜像被覆盖为正式版本（如 `v0.1.96`）；若在该构建完成前就 `docker pull`，面板会暂时显示 `dev-<sha>`，等 release 工作流结束后重新 `docker compose pull && up -d` 即可。

## 证书

```bash
# 在 ips-3 上（root）：DNS 已指向 103.207.68.201 后执行（幂等）
cp /opt/xhx2api/nginx/xhx2api.1task.cn.conf /www/server/panel/vhost/nginx/
nginx -t && nginx -s reload
bash /opt/xhx2api/nginx/apply-https.sh
```

acme.sh 自动续期，`reloadcmd` 已配。到期前 30 天会自动续，无需人工干预。

## 备份

`auths` 与 `data` 是**有状态**的，升级/迁移前先备份。注意 `data/images` 可能有几个 GB
（默认上限 2GB），只想留状态就别把图打包进去：

```bash
tar czf /root/xhx2api-backup-$(date +%F).tar.gz -C /opt/xhx2api auths conf \
  --exclude='data/images' data
```

## 注意

- **同一账号不要同时在两处跑**：ai-prod 与本机的旧实例必须停掉，否则 refresh token
  轮换会互相顶掉，表现为随机掉登录。
- `auths/*.json` 等同明文密码，不要进 git、不要贴聊天记录。
- nginx 的 `proxy_read_timeout 3600s` 是给生图和慢对话留的：上游实测同一模型
  12s→137s 波动，默认 60s 会掐断，表现为「网关卡死」。
- 本机 nginx 同时服务 todayai2api / phanthy2api / xhx2api 等多个站点，
  改 vhost 只改自己的文件，`nginx -t` 通过后再 reload。
