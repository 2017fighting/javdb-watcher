// 本文件是 appapi 的设备身份：X-JD v2 的签名密钥不是常量，是服务端签发给
// 「一台设备」的 secret，因此每台客户端都要先登记一次。
package appapi

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// Device 是一台已登记设备的身份。
//
// ID（形如 `zgderkluz0.xxx`）随每个请求走 `x-jd-device`，不是秘密；Secret 是
// 签名密钥，是这份协议里真正的凭据。
type Device struct {
	ID     string
	Secret string
}

// RegisterFunc 向服务端登记一台新设备。
type RegisterFunc func(ctx context.Context) (Device, error)

// errIncompleteDevice 说明登记响应回来了但缺字段 —— 记下它比记下半个设备有用。
var errIncompleteDevice = errors.New("设备登记返回的凭据不完整")

// DeviceManager 持有一台设备的凭据，并把并发请求的登记合并成一次。
//
// 为什么必须有它（而不是每个请求各登记一次）：`internal/javdb` 是**每次操作新建一个
// Client** 的（token 从调用点传进来），设备若挂在 Client 上，一轮 poll 就会登记出
// 十几次设备。设备是实例级的，所以它挂在 Integration 上，随每个 Client 注入。
//
// 凭据只存在内存里，进程重启换一台新设备。这是刻意的：设备标识的是「一个客户端实例」，
// 事实上的生命周期就是进程；并且它不是用户配置，不该进设置域的表。登记是幂等的一次
// POST，代价远小于为一个派生凭据新增一列凭据、一条迁移与一道门禁。真需要跨重启复用时，
// 在这个类型上加一个 Store 接缝即可（Load 非空则跳过登记）。
type DeviceManager struct {
	mu     sync.Mutex
	device Device
	valid  bool

	// registering 与 done 让并发的首次请求共享同一次登记，而不是各登记一台。
	registering bool
	done        chan struct{}
}

// NewDeviceManager 返回一台尚未登记的设备。
func NewDeviceManager() *DeviceManager { return &DeviceManager{} }

// StaticDevice 返回一台预置凭据的设备管理器：它不再登记。
//
// 给测试与显式注入用（测试的 HTTP fake 不必实现 /api/v2/devices）。
func StaticDevice(device Device) *DeviceManager {
	return &DeviceManager{device: device, valid: device.ID != "" && device.Secret != ""}
}

// Credentials 返回可用设备凭据；尚未登记时调用 register 并把结果记住。
//
// 并发调用共享同一次登记：先到者登记，其余等它的结果（等的人可以在自己的 ctx
// 取消时返回）。登记失败不缓存，下一次请求会再试 —— 上游抖动不该让这台实例
// 永久停在「没有设备」。
func (m *DeviceManager) Credentials(ctx context.Context, register RegisterFunc) (Device, error) {
	if m == nil {
		return Device{}, errors.New("没有设备管理器：appapi.Client 需要一份设备凭据来源")
	}
	for {
		m.mu.Lock()
		if m.valid {
			device := m.device
			m.mu.Unlock()
			return device, nil
		}
		if m.registering {
			done := m.done
			m.mu.Unlock()
			select {
			case <-ctx.Done():
				return Device{}, ctx.Err()
			case <-done:
			}
			continue
		}
		m.registering = true
		m.done = make(chan struct{})
		m.mu.Unlock()

		device, err := register(ctx)
		if err == nil && (device.ID == "" || device.Secret == "") {
			err = errIncompleteDevice
		}

		m.mu.Lock()
		if err == nil {
			m.device = device
			m.valid = true
		}
		close(m.done)
		m.done = nil
		m.registering = false
		m.mu.Unlock()

		if err != nil {
			return Device{}, err
		}
		return device, nil
	}
}

// Invalidate 丢弃与 stale 相同的当前凭据：下一次 Credentials 会重新登记。
//
// 只认「还是不是同一台」：两个请求同时撞上 DeviceExpired 时，先到者已换上新设备，
// 后到者的 stale 对不上，不该把刚登记好的那台也丢掉。
func (m *DeviceManager) Invalidate(stale Device) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.valid && m.device == stale {
		m.device = Device{}
		m.valid = false
	}
}

// String 让日志里出现的是设备 id 而不是（哪怕掩码过的）密钥。
func (d Device) String() string { return fmt.Sprintf("device(%s)", d.ID) }
