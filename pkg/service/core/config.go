package core

import "context"

// ConfigLoader 提供应用生命周期所需的配置读取和变更监听。
type ConfigLoader interface {
	// Unmarshal 将当前配置反序列化到 dst。
	Unmarshal(dst any) error
	// Watch 在每次配置变更时异步调用 fn，ctx 取消后停止监听。
	Watch(ctx context.Context, fn func())
}
