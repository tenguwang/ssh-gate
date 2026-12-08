# ssh-gate — 多跳 SSH 内网代理网关（TCP / SOCKS5 / HTTP）

> 支持一键代理云上内网数据库（PostgreSQL / MySQL / Redis 等）以及云上内网 Web 控制台（Nacos / Grafana / Kibana 等），安全组无需向公网开放业务端口。

## 1. 这个工具是干嘛的？

当你遇到下面这种情况时，就该用 `ssh-gate`：
- 线上数据库（RDS / Redis）或内部控制台（Nacos / Grafana / Kibana）部署在云上内网，安全组不允许对公网开放业务端口；
- 线上跳板机限制了 SSH 来源 IP（例如仅放行公司固定出口或内网堡垒机 `192.168.10.12`）；
- 手上有多套云上环境和服务，在 Navicat 或浏览器里反复配置多跳 SSH 隧道非常繁琐。

`ssh-gate` 帮你把**云上多套数据库与 Web 控制台**统一映射为本地或内网端口，客户端直连即可，**无需再单独配 SSH 隧道**。

### 流量走向一览

#### 方式一：部署在内网跳板机上（最推荐，电脑零配置，全天常驻）

```mermaid
flowchart LR
    subgraph Office["办公网（本机客户端）"]
        Navicat["Navicat / psql"]
        Browser["浏览器"]
    end

    subgraph Bastion["公司内网跳板机 (192.168.10.12)"]
        Gate["ssh-gate 常驻服务\nTCP :15432 | HTTP :18848 | SOCKS5 :10801"]
    end

    subgraph Cloud["云上私网 VPC（安全组仅放行 SSH）"]
        ECS["云上跳板机 (203.0.113.51:10022)"]
        RDS["云上内网 RDS\npg-prod.internal:5499"]
        Nacos["云上内网 Nacos\n127.0.0.1:8848"]
    end

    Navicat -->|"直连 192.168.10.12:15432 (关掉 SSH)"| Gate
    Browser -->|"访问 http://192.168.10.12:18848/nacos"| Gate
    Gate ==>|"单条 SSH 加密隧道多路复用"| ECS
    ECS -->|"VPC 内网访问"| RDS
    ECS -->|"VPC 内网访问"| Nacos
```

#### 方式二：运行在自己电脑上（Mac / Linux，打开即用）

```mermaid
flowchart LR
    subgraph Local["本机电脑 (127.0.0.1)"]
        Client["Navicat / 浏览器"]
        LocalGate["ssh-gate\n:15432 / :18848"]
    end

    subgraph Corp["公司内网"]
        Jump["内网堡垒机 (192.168.10.12:10022)"]
    end

    subgraph Cloud["云上私网 VPC"]
        ECS["云上跳板机 (203.0.113.51:10022)"]
        Target["内网 RDS / Nacos Web"]
    end

    Client -->|"直连 127.0.0.1:端口"| LocalGate
    LocalGate ==>|"SSH 第 1 跳"| Jump
    Jump ==>|"SSH 第 2 跳"| ECS
    ECS -->|"VPC 内网访问"| Target
```

---

## 2. 准备工作（编译可执行文件）

在你的开发机（安装了 Go）的项目目录下执行：

```bash
make all
```

执行完会在 `bin/` 目录生成两个**单文件、零依赖**的程序（拷走就能直接跑）：
- `bin/ssh-gate`：给你本机 **Mac** 用
- `bin/ssh-gate-linux-amd64`：给 **Linux 服务器**（如 `192.168.10.12`）用

---

## 3. 保姆级上手：部署到 Linux 跳板机（推荐方式）

假设你要把程序部署到内网跳板机 `192.168.10.12`，通过线上服务器 `203.0.113.51:10022` 访问云上内网 PG 数据库。

### 第 1 步：准备目录与程序

先把本机的 `bin/ssh-gate-linux-amd64` 传到服务器，然后登录服务器执行：

```bash
sudo mkdir -p /opt/ssh-gate
sudo cp ~/ssh-gate-linux-amd64 /opt/ssh-gate/ssh-gate
sudo chown -R $USER:$USER /opt/ssh-gate
chmod 750 /opt/ssh-gate/ssh-gate
```

### 第 2 步：写配置文件 `/opt/ssh-gate/tunnels.yaml`

配置文件按模块分成四块：**全局设置 (`defaults`)**、**跳板机 (`hosts`)**、**TCP 端口转发 (`tunnels`)**、**Web 反向代理 (`http_proxies`，按需开启)**。

直接照抄下面的模板，把尖括号 `<...>` 里的内容换成你自己的即可：

```yaml
defaults:
  bind_host: 192.168.10.12        # 监听在这台跳板机的内网 IP 上（Navicat / 浏览器就访问这个 IP）
  dial_timeout: 10                # 连接超时（秒）
  server_alive_interval: 30       # 每 30 秒发一次心跳，防止隧道断线
  server_alive_count_max: 3       # 连续 3 次心跳失败自动断开并重连
  reconnect_delay: 3
  insecure_ignore_host_key: true

# 1. 定义线上跳板机（写一次，下面多条数据库和 Web 通道都可以复用同一条 SSH 连接）
hosts:
  cloud_ecs:                                    # 自定义别名，下面 via 引用这个名字
    host: 203.0.113.51                          # 线上服务器公网 IP
    port: 10022                                 # 线上服务器 SSH 端口
    user: <线上SSH用户名>                        # 例如 ops / root / ubuntu
    identity_file: ~/.ssh/id_rsa                # 这台跳板机上用来登录线上服务器的私钥
    passphrase_env: CLOUD_ECS_KEY_PASS          # 如果私钥有密码，写环境变量名（与 .env 对应）；无密码可删掉这行

# 2. 定义 TCP 转发通道（适合 PostgreSQL / MySQL / Redis 等数据库或任意 TCP 服务）
tunnels:
  - name: 线上-PG主库
    enabled: true                               # true=启用，false=临时关闭
    local_port: 15432                           # 你自己定一个不冲突的端口，Navicat 就连这个端口
    via: [cloud_ecs]                            # 走上面 hosts 里定义的跳板机别名
    remote: pg-prod.internal.example.com:5499   # 线上数据库真实地址:真实端口

  - name: 线上-业务库2
    enabled: false
    local_port: 13306
    via: [cloud_ecs]
    remote: mysql-prod.internal.example.com:3306

# 3. 定义 HTTP/HTTPS 反向代理（适合 Nacos / Grafana / Kibana 等云上内网 Web 页面，按需启用）
http_proxies:
  - name: 线上-Nacos控制台
    enabled: true
    local_port: 18848                           # 浏览器直接访问 http://192.168.10.12:18848/nacos
    via: [cloud_ecs]
    target: http://127.0.0.1:8848               # 云上内网 Web 服务地址（支持 http:// 或 https://）
    # host_header: nacos.internal.example.com   # 可选：若云上挂了 Nginx 按域名分流，填对应域名
    insecure_skip_verify: true                  # 可选：target 为 https 且使用自签证书时设为 true
```

> **新手最容易搞混的两个端口**：
> - `local_port`（如 `15432`、`18848`）= **入口端口**，是你自己在 **Navicat 或浏览器里访问的端口**，所有通道不能重复。
> - `remote` / `target` 里的端口（如 `:5499`、`:8848`）= **线上服务的真实端口**。

### 第 3 步：配置私钥密码文件 `/opt/ssh-gate/.env`（私钥无密码可跳过）

如果你的 SSH 私钥设置了密码（passphrase），创建 `/opt/ssh-gate/.env`：

```dotenv
# 格式必须是 变量名=密码，不要写 export，也不要在等号两边加空格
# 变量名必须和 tunnels.yaml 里的 passphrase_env 一字不差
CLOUD_ECS_KEY_PASS=你的私钥密码
```

> 如果密码里有 `$`、`#`、空格等特殊字符，用单引号包起来：`CLOUD_ECS_KEY_PASS='你的#密码$'`。

收紧文件权限（防止别人看到配置和密码）：

```bash
chmod 600 /opt/ssh-gate/tunnels.yaml /opt/ssh-gate/.env
```

### 第 4 步：校验配置 + 先手动试跑一次

```bash
cd /opt/ssh-gate

# 1. 先检查配置文件有没有写错（不会真正启动）
./ssh-gate -c tunnels.yaml -check
```

你会看到类似下面的表格，核对**监听地址**和**目标地址**完全正确：

```text
配置文件校验通过: tunnels.yaml

类型   名称             监听地址                 目标地址                            跳板链路
TCP   线上-PG主库       192.168.10.12:15432     pg-prod.internal.example.com:5499   cloud_ecs
HTTP  线上-Nacos控制台   192.168.10.12:18848     http://127.0.0.1:8848               cloud_ecs
```

确认无误后，手动加载 `.env` 前台试跑：

```bash
set -a && source .env && set +a
./ssh-gate -c tunnels.yaml
```

看到下面这行日志，就说明**跳板机已经打通了**：
```text
level=INFO msg="SSH 跳板链路建立成功" chain=cloud_ecs(203.0.113.51:10022)
```

此时先按 `Ctrl+C` 退出前台测试，进入第 5 步配置开机自启。

### 第 5 步：配置 `systemd` 后台常驻与开机自启

直接复制整段执行（会自动把日志写到 `/opt/ssh-gate/ssh-gate.log`）：

```bash
sudo tee /etc/systemd/system/ssh-gate.service >/dev/null <<'EOF'
[Unit]
Description=ssh-gate Multi-Channel SSH Database Proxy
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=ops
WorkingDirectory=/opt/ssh-gate
EnvironmentFile=-/opt/ssh-gate/.env
ExecStart=/opt/ssh-gate/ssh-gate -c /opt/ssh-gate/tunnels.yaml
ExecReload=/bin/kill -HUP $MAINPID
StandardOutput=append:/opt/ssh-gate/ssh-gate.log
StandardError=append:/opt/ssh-gate/ssh-gate.log
Restart=always
RestartSec=3
LimitNOFILE=65535

[Install]
WantedBy=multi-user.target
EOF

sudo systemctl daemon-reload
sudo systemctl enable --now ssh-gate
sudo systemctl status ssh-gate --no-pager
```

*(如果你的服务器登录用户不是 `ops`，把上面 `User=ops` 改成你自己的用户名。)*

### 第 6 步：在 Navicat 里连接数据库

打开 Navicat 新建或修改连接：
1. **SSH 页**：**取消勾选**“使用 SSH 隧道”（重要！代理已经帮你走完 SSH 了）。
2. **常规页**：
   - **主机**：填 `192.168.10.12`（即 `bind_host`）
   - **端口**：填 `15432`（即该库对应的 `local_port`）
   - **用户名 / 密码**：填线上数据库原本的账号密码
3. 点击 **测试连接**，完成！

---

## 4. 如果只想在自己 Mac 电脑上跑（不装服务器）

1. 复制本地模板为 `tunnels.yaml`：
   ```bash
   cp configs/tunnels.local.yaml tunnels.yaml
   ```
2. 编辑 `tunnels.yaml`，把 `hosts` 里的用户名/私钥路径，以及 `tunnels` 里的 `remote: 域名:端口` 改成你自己的。
   - 注意：`via: [bastion, cloud_ecs]` 表示两跳（本机 → bastion → cloud_ecs）。
3. 启动程序：
   ```bash
   ./bin/ssh-gate -c tunnels.yaml
   ```
   - 如果私钥有密码：本机如果已在 Keychain/ssh-agent 解锁会自动复用；否则终端会提示你输入一次密码（隐藏显示），之后全程自动重连不再重复问。
4. Navicat **关闭 SSH**，主机填 `127.0.0.1`，端口填 `15432` 即可。

---

## 5. 日常维护常用命令（收藏备用）

```bash
# 1. 查看实时日志
tail -f /opt/ssh-gate/ssh-gate.log

# 2. 新增/修改数据库通道后：先校验，再无感热重载（正在跑的 Navicat 查询不会断开！）
/opt/ssh-gate/ssh-gate -c /opt/ssh-gate/tunnels.yaml -check
sudo systemctl reload ssh-gate

# 3. 修改了 .env 密码文件后：重启服务生效
sudo systemctl restart ssh-gate

# 4. 查看当前服务状态
sudo systemctl status ssh-gate --no-pager
```

---

## 6. 进阶玩法（按需使用）

### 6.1 线上库特别多，不想逐个写端口 → 开启 SOCKS5 动态代理

在 `tunnels.yaml` 里加上 `socks5:` 配置段：

```yaml
socks5:
  - name: 线上-动态代理
    enabled: true
    local_port: 10801
    via: [cloud_ecs]
    # 可选：加一层代理账号密码更安全
    # username: dbproxy
    # password_env: SOCKS5_PROXY_PASS
```

重载后，在 Navicat 的**代理设置**里选 `SOCKS5`，填入 `192.168.10.12:10801`，常规页直接填线上数据库**真实的域名和端口**即可，以后线上加新库不用改配置文件。

### 6.2 `http_proxies` 字段完整说明（代理 Nacos、Grafana、Kibana 等 Web 页面）

安全组无需对公网开放 `8848` 等端口，走已有的 SSH 跳板链路即可访问：

| 字段 | 必填 | 说明 |
| :--- | :--- | :--- |
| `name` | 否 | 通道名称，方便在日志和状态表里辨认 |
| `enabled` | 否 | 是否启用，默认 `true`，设 `false` 可临时关闭 |
| `bind_host` | 否 | 单独指定监听 IP，不写默认继承 `defaults.bind_host` |
| `local_port` | **是** | 本地/跳板机监听端口（如 `18848`），浏览器就访问这个端口 |
| `via` | **是** | 跳板链路列表（引用 `hosts` 里的别名，支持单跳和多跳） |
| `target` | **是** | 云上内网 Web 地址，支持 `http://` 或 `https://`（如 `http://127.0.0.1:8848`） |
| `host_header` | 否 | 强制改写发往后端的 `Host` 请求头（云上挂了按域名分流的 Nginx/Ingress 时使用，默认自动取 `target` 里的主机名） |
| `insecure_skip_verify` | 否 | 当 `target` 是 `https://` 且使用自签证书时设为 `true` 跳过证书校验 |

> **提示**：如果远端 Web 返回了指向内网域名的 `301/302` 重定向（例如 `http://nacos.internal:8848/nacos/`），`ssh-gate` 会自动改写为相对路径 `/nacos/`，防止浏览器跳转到不可达的内网地址。

### 6.3 如果某台线上服务器只能用密码登录（没有私钥）

在 `hosts.<别名>` 里删掉 `identity_file`，改用 `password_env: MY_SSH_PASS`，并在 `.env` 中写入 `MY_SSH_PASS=你的SSH密码`。

---

## 7. 常见报错排查清单（遇到报错先查这里）

| 现象 / 报错信息 | 原因 | 解决方法 |
| :--- | :--- | :--- |
| 明明写了 `.env`，启动还是提示 `请输入 SSH 私钥的口令:` | `tunnels.yaml` 里没写 `passphrase_env`，或者名字和 `.env` 里的变量名拼写不一致 | 检查 `hosts.<别名>.passphrase_env` 与 `.env` 中的变量名是否完全一致；手动启动前需执行 `set -a && source .env && set +a` |
| 报错 `Name or service not known`，且目标地址带方括号如 `[域名:5499]:5432` | 在 `remote_host` 里写了 `:端口` 又留着 `type: pg` | 统一改成单行 `remote: 域名:5499`，删掉 `type` 行即可 |
| 启动报错 `监听地址冲突` | 两个通道（或 `tunnels` 和 `socks5`）填了同一个 `local_port` | 改成不同的 `local_port`（如 `15432`、`15433`） |
| 启动报错 `bind: address already in use` | 端口已被旧进程或其他程序占用 | 执行 `pkill -f ssh-gate` 停掉旧测试进程，或换一个 `local_port` |
| Navicat 连不上，日志无任何输出 | 本机到 `192.168.10.12:<端口>` 被防火墙拦住，或 `bind_host` 写成了 `127.0.0.1` | 确认 `bind_host` 是 `192.168.10.12`；检查跳板机 `ufw`/`iptables` 是否放行了该端口 |

---

## 8. 安全提醒

1. **不要把 `.env` 和真实 `tunnels.yaml` 提交到 Git**（项目 `.gitignore` 已默认忽略）。
2. 当 `bind_host` 设为 `192.168.10.12` 时，内网同网段主机都能访问这些转发端口；建议在 `192.168.10.12` 上用 `ufw`/`iptables` 仅放行你的办公机 IP，或把 `bind_host` 改为 `127.0.0.1` 并在 Navicat 里统一加一层 `192.168.10.12:10022` 的 SSH 隧道。
