# co-proxy

多协议代理服务器，支持 SOCKS5、SOCKS4a 和 HTTP/HTTPS 协议，提供灵活的后端路由和用户管理功能。

## 功能特性

- **多协议支持**：SOCKS5（用户名/密码认证）、SOCKS4a、HTTP/HTTPS CONNECT
- **灵活后端**：支持直连、SOCKS5 链式代理、SSH 隧道
- **用户管理**：基于用户的认证和路由，支持按国家/地区分组
- **管理界面**：Web UI 和 REST API
- **出口 IP 监控**：定时检测出口 IP，支持多 API 回退

## 快速开始

### 编译

```bash
go build -o co-proxy
```

### 配置

编辑 `config.yaml`：

```yaml
listen: ":1080"                    # 代理服务监听地址
admin_listen: "127.0.0.1:8080"     # 管理 API 监听地址
database:
  path: "./data/proxy.db"          # SQLite 数据库路径
gfw_socks5:                        # 基础 SOCKS5 网关
  address: "127.0.0.1:1081"
  username: ""
  password: ""
exit_ip:
  interval: "5m"                   # IP 检测间隔
  apis:
    - "https://api.ipify.org"
    - "https://ifconfig.me/ip"
enabled_countries:                 # 可选国家/地区列表
  - Singapore
  - United States
  - Japan
```

### 运行

```bash
./co-proxy
```

## 使用方式

### 代理连接

客户端使用 SOCKS5 连接代理服务器，提供用户名和密码进行认证：

```bash
# curl 示例
curl -x socks5://username:password@127.0.0.1:1080 https://api.ipify.org

# HTTP 代理
curl -x http://username:password@127.0.0.1:1080 https://api.ipify.org
```

### 管理 API

#### 用户管理

```bash
# 获取用户列表
curl http://127.0.0.1:8080/api/users

# 创建用户
curl -X POST http://127.0.0.1:8080/api/users \
  -H "Content-Type: application/json" \
  -d '{
    "username": "user1",
    "password": "pass123",
    "group": "Singapore",
    "backend_type": "socks5",
    "backend_params": "{\"address\":\"1.2.3.4:1080\",\"username\":\"u\",\"password\":\"p\"}"
  }'

# 获取单个用户
curl http://127.0.0.1:8080/api/users/user1

# 更新用户
curl -X PUT http://127.0.0.1:8080/api/users/user1 \
  -H "Content-Type: application/json" \
  -d '{"password": "newpass"}'

# 删除用户
curl -X DELETE http://127.0.0.1:8080/api/users/user1
```

#### 其他接口

```bash
# 获取出口 IP
curl http://127.0.0.1:8080/api/exit-ip

# 获取可用国家列表
curl http://127.0.0.1:8080/api/countries

# OpenAPI 文档
curl http://127.0.0.1:8080/openapi.json
```

### Web 管理界面

访问 `http://127.0.0.1:8080` 打开管理界面，可进行：
- 查看和刷新出口 IP
- 用户的增删改查
- 自动生成密码

## 后端类型

| 类型 | 说明 | 参数示例 |
|------|------|----------|
| `direct` | 通过基础网关直连 | `{}` |
| `socks5` | 链式 SOCKS5 代理 | `{"address":"ip:port","username":"u","password":"p"}` |
| `ssh` | SSH 隧道 | `{"address":"ip:22","username":"u","password":"p"}` |

## 测试

```bash
# 运行所有测试
go test -v ./...

# 运行单个测试
go test -run TestSocks5Flow -v ./...
```

## 项目结构

```
├── main.go          # 主程序：代理服务器、管理 API
├── backend.go       # 后端实现：SOCKS5、SSH 拨号器
├── main_test.go     # 测试用例
├── config.yaml      # 配置文件
├── web/
│   ├── index.html   # 管理界面
│   └── openapi.html # API 文档查看器
└── data/
    └── proxy.db     # SQLite 数据库（自动创建）
```

## 许可证

MIT License
