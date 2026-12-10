module ccrush

go 1.24

require (
	github.com/gorilla/websocket v1.5.3
	improto v0.0.0
)

require (
	github.com/google/uuid v1.6.0 // indirect
	github.com/open-dingtalk/dingtalk-stream-sdk-go v0.9.2-beta.1 // indirect
)

replace improto => ./im-proto

replace github.com/open-dingtalk/dingtalk-stream-sdk-go => ./im-proto/third_party/dingtalk-stream-sdk-go
