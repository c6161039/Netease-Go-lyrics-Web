# Netease-Go-lyrics

Gin WebAPI for NetEase Music and QQ Music.  

```
{
  "progress": 0.0,
  "title": "",
  "artist": "",
  "source": "none",
  "elapsed": "00:00",
  "duration": "00:00",
  "position": "00:00 / 00:00",
  "status": "stopped",
  "lyric": ""
}
```

- `progress`: 百分比 (0-100)
- `title`: 歌名
- `artist`: 歌手
- `source`: `netease` / `tencent` / `none`
- `elapsed`: 播放时间
- `duration`: 总长
- `position`: `elapsed / duration`
- `status`: `playing` / `paused` / `stopped`
- `lyric`: 歌词

## 歌词来源
- 网易云：通过官方歌词接口获取
- QQ 音乐：通过搜索接口获取 `songmid` 后，再请求歌词接口


## 运行

```bash
go mod tidy
go run .
```

启动后访问：
```
默认端口 8087
http://localhost:8087/

./main.exe -port 23333
```
