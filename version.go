package main

// appVersion 由构建时注入：go build -ldflags "-X main.appVersion=1.0.0"；
// 直接 go run 时为 "dev"。GUI 模式经 mygo 打包时在 mygo.json 中声明版本（见 app.go）。
var appVersion = "dev"
