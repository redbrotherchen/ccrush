module improto

go 1.24

require (
	github.com/gorilla/websocket v1.5.3
	github.com/open-dingtalk/dingtalk-stream-sdk-go v0.9.2-beta.1
)

require (
	github.com/google/uuid v1.6.0 // indirect
	github.com/stretchr/testify v1.12.1 // indirect; SDK 测试用，本地已有此版本
	go.yaml.in/yaml/v3 v3.0.6 // indirect
)

replace github.com/open-dingtalk/dingtalk-stream-sdk-go => ./third_party/dingtalk-stream-sdk-go
