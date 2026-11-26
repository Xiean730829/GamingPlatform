# GamingPlatform 故事链功能验证指南

## 第一步：启动服务

在 PowerShell 中执行：

```powershell
cd d:/linx/GamingPlatform
./gaming-platform.exe -http 127.0.0.1:18788 -data ./data
```

或者直接用 go run：

```powershell
cd d:/linx/GamingPlatform
go run ./cmd/gaming-platform -http 127.0.0.1:18788 -data ./data
```

**预期输出**：
```
INFO 游戏大厅平台已启动 addr=127.0.0.1:18788 data=./data modules=voice-pool,story-chain
```

## 第二步：运行测试脚本

在**另一个** PowerShell 窗口中：

```powershell
cd d:/linx/GamingPlatform
./test-story-chain.ps1
```

## 预期测试结果

测试脚本会验证以下场景：

### ✅ 场景1：创建故事
- 玩家A（小明）创建新故事，第一层："我在地图背后发现了一扇门"

### ✅ 场景2：匹配并接续
- 玩家B（小红）匹配到A的故事
- 玩家B追加第二层："门后面有一只会说话的小狐狸"

### ✅ 场景3：防止自己接到自己
- 玩家A再次尝试匹配
- **应该匹配不到**（因为A已经参与了这条故事）
- 输出：`"matched": false`

### ✅ 场景4：第三位玩家
- 玩家C（小刚）匹配到同一条故事
- 看到A和B的两层内容
- 追加第三层："小狐狸带我们找到了宝藏"

### ✅ 场景5：完整故事
- 获取完整故事详情
- 验证3个片段按position升序排列
- 验证participants包含：player-a, player-b, player-c

## 验证要点

### 1. 故事链结构
```json
{
  "story": {
    "id": "...",
    "version": 3,
    "segment_count": 3,
    "participants": ["player-a", "player-b", "player-c"]
  },
  "segments": [
    {"position": 1, "author_id": "player-a", "text": "..."},
    {"position": 2, "author_id": "player-b", "text": "..."},
    {"position": 3, "author_id": "player-c", "text": "..."}
  ]
}
```

### 2. 防止自己接到自己
当玩家A尝试再次匹配时：
```json
{
  "matched": false,
  "reason": "no_available_story"
}
```

### 3. 版本控制
每次追加片段后，`version` 递增，`segment_count` 递增。

## 手动API测试

如果自动脚本有问题，可以手动测试：

```powershell
# 1. 健康检查
curl http://127.0.0.1:18788/healthz

# 2. 列出主题
curl -X POST http://127.0.0.1:18788/v1/story/themes `
  -H "Content-Type: application/json" `
  -d '{"game_id":"story-relay"}'

# 3. 创建故事
curl -X POST http://127.0.0.1:18788/v1/story/create `
  -H "Content-Type: application/json" `
  -d '{"theme_id":"forest-adventure","player_id":"test-a","player_name":"测试A","clip_id":"clip-001","text":"测试第一层"}'

# 4. 匹配故事（替换<story-id>）
curl -X POST http://127.0.0.1:18788/v1/story/match `
  -H "Content-Type: application/json" `
  -d '{"game_id":"story-relay","theme_id":"forest-adventure","player_id":"test-b","max_segments":9}'

# 5. 追加片段（替换<story-id>）
curl -X POST http://127.0.0.1:18788/v1/story/append `
  -H "Content-Type: application/json" `
  -d '{"story_id":"<story-id>","player_id":"test-b","player_name":"测试B","clip_id":"clip-002","text":"测试第二层","expect_version":1}'

# 6. 获取故事详情（替换<story-id>）
curl http://127.0.0.1:18788/v1/story/<story-id>
```

## 常见问题排查

### 编译错误
```powershell
cd d:/linx/GamingPlatform
go mod tidy
go build ./cmd/gaming-platform
```

### 端口被占用
修改启动命令中的端口号：
```powershell
./gaming-platform.exe -http 127.0.0.1:18789 -data ./data
```

### 数据库文件权限问题
删除旧数据重新开始：
```powershell
Remove-Item -Recurse -Force ./data
mkdir data
```

### 查看日志
服务默认输出到标准输出，检查启动窗口的日志。

## 下一步

GamingPlatform 故事链验证通过后，继续完成：

1. **原声池对接**：确保每个clip_id都对应真实可用的录音
2. **story-relay-mcp 改造**：调用这些API实现游戏流程
3. **灵矽电话验证**：真实设备测试

---

**当前状态**：GamingPlatform 故事链底层已完成，可进行功能验证。
