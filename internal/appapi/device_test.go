package appapi

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestDeviceRegistersOnceAndCaches 钉住：首次取凭据才登记，之后复用同一台。
//
// 设备是实例级身份；每次都登记会让一轮 poll 向服务端造出十几台设备。
func TestDeviceRegistersOnceAndCaches(t *testing.T) {
	m := NewDeviceManager()
	calls := 0
	register := func(context.Context) (Device, error) {
		calls++
		return Device{ID: "zgderkluz0.first", Secret: "s1"}, nil
	}

	for i := 0; i < 3; i++ {
		d, err := m.Credentials(context.Background(), register)
		if err != nil {
			t.Fatalf("Credentials: %v", err)
		}
		if d.ID != "zgderkluz0.first" {
			t.Errorf("第 %d 次拿到的是 %q，应当复用首台", i, d.ID)
		}
	}
	if calls != 1 {
		t.Errorf("登记了 %d 次, want 1", calls)
	}
}

// TestDeviceConcurrentFirstUseSharesOneRegistration 钉住：并发首次请求共享一次登记。
//
// poll、订阅与面板的「测试连接」可能同时起跑；没有这道合并，三处各自登记三台。
func TestDeviceConcurrentFirstUseSharesOneRegistration(t *testing.T) {
	m := NewDeviceManager()
	var calls atomic.Int32
	release := make(chan struct{})
	registerStarted := make(chan struct{})
	var startedOnce sync.Once
	register := func(context.Context) (Device, error) {
		calls.Add(1)
		startedOnce.Do(func() { close(registerStarted) })
		<-release // 让并发调用都堆在「登记中」
		return Device{ID: "zgderkluz0.shared", Secret: "s"}, nil
	}

	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	start := make(chan struct{})
	calling := make(chan struct{}, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			calling <- struct{}{}
			_, errs[i] = m.Credentials(context.Background(), register)
		}(i)
	}
	close(start)
	for i := 0; i < n; i++ {
		<-calling
	}
	select {
	case <-registerStarted:
	case <-time.After(time.Second):
		t.Fatal("registration did not start")
	}
	close(release)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Errorf("并发首次取凭据登记了 %d 次, want 1", got)
	}
	for i, err := range errs {
		if err != nil {
			t.Errorf("第 %d 个等待方报错: %v", i, err)
		}
	}
}

// TestDeviceRegistrationFailureIsNotCached 钉住：登记失败不缓存，下一次会再试。
//
// 上游抖一下不该让这台实例永久停在「没有设备」。
func TestDeviceRegistrationFailureIsNotCached(t *testing.T) {
	m := NewDeviceManager()
	calls := 0
	register := func(context.Context) (Device, error) {
		calls++
		if calls == 1 {
			return Device{}, errors.New("握手被断")
		}
		return Device{ID: "zgderkluz0.retry", Secret: "s"}, nil
	}

	if _, err := m.Credentials(context.Background(), register); err == nil {
		t.Fatal("第一次登记失败应当报错")
	}
	d, err := m.Credentials(context.Background(), register)
	if err != nil {
		t.Fatalf("第二次应当成功: %v", err)
	}
	if d.ID != "zgderkluz0.retry" || calls != 2 {
		t.Errorf("device=%+v calls=%d", d, calls)
	}
}

// TestDeviceIncompleteRegistrationIsRejected 钉住：响应缺字段时不算登记成功。
//
// 半个设备存下来，后面每个请求都会用空 secret 签名，错更难查。
func TestDeviceIncompleteRegistrationIsRejected(t *testing.T) {
	m := NewDeviceManager()
	for _, d := range []Device{{ID: "x"}, {Secret: "s"}, {}} {
		_, err := m.Credentials(context.Background(), func(context.Context) (Device, error) { return d, nil })
		if err == nil {
			t.Errorf("不完整凭据 %+v 应当报错", d)
		}
	}
}

// TestDeviceInvalidateOnlyDropsTheStaleOne 钉住 Invalidate 的「只认同一台」：
// 两个请求同时撞上 DeviceExpired，后到者的 stale 不该把先到者刚换好的新设备也丢掉。
func TestDeviceInvalidateOnlyDropsTheStaleOne(t *testing.T) {
	m := NewDeviceManager()
	register := func(context.Context) (Device, error) {
		return Device{ID: "zgderkluz0.new", Secret: "s2"}, nil
	}
	stale := Device{ID: "zgderkluz0.old", Secret: "s1"}

	// 先到者：丢旧的、换成新的。
	m.Invalidate(stale)
	d, err := m.Credentials(context.Background(), register)
	if err != nil {
		t.Fatalf("Credentials: %v", err)
	}
	if d.ID != "zgderkluz0.new" {
		t.Fatalf("应当拿到新设备，得到 %+v", d)
	}

	// 后到者带着旧设备的 stale 来丢：不该把新设备丢掉。
	m.Invalidate(stale)
	again, err := m.Credentials(context.Background(), func(context.Context) (Device, error) {
		t.Error("新设备不该被重新登记")
		return Device{ID: "zgderkluz0.third", Secret: "s3"}, nil
	})
	if err != nil || again.ID != "zgderkluz0.new" {
		t.Errorf("Invalidate 丢掉了新设备：again=%+v err=%v", again, err)
	}

	// 丢的正是当前这台时才丢。
	m.Invalidate(d)
	if _, err := m.Credentials(context.Background(), func(context.Context) (Device, error) {
		return Device{ID: "zgderkluz0.fourth", Secret: "s4"}, nil
	}); err != nil {
		t.Fatalf("丢弃当前设备后应当重新登记: %v", err)
	}
}

// TestStaticDeviceNeverRegisters 钉住测试用的预置设备：设了就不再登记。
func TestStaticDeviceNeverRegisters(t *testing.T) {
	m := StaticDevice(Device{ID: "zgderkluz0.preset", Secret: "p"})
	d, err := m.Credentials(context.Background(), func(context.Context) (Device, error) {
		t.Error("预置设备不该登记")
		return Device{}, nil
	})
	if err != nil || d.ID != "zgderkluz0.preset" {
		t.Errorf("d=%+v err=%v", d, err)
	}
	if StaticDevice(Device{}).valid {
		t.Error("空预置设备不该被当成有效")
	}
}

// TestDeviceWaiterHonorsContextCancel 钉住：等别人登记时，自己的 ctx 取消能及时返回。
func TestDeviceWaiterHonorsContextCancel(t *testing.T) {
	m := NewDeviceManager()
	release := make(chan struct{})
	registerEntered := make(chan struct{})
	var enteredOnce sync.Once
	register := func(context.Context) (Device, error) {
		enteredOnce.Do(func() { close(registerEntered) })
		<-release
		return Device{ID: "zgderkluz0.slow", Secret: "s"}, nil
	}
	done := make(chan error, 1)
	go func() {
		_, err := m.Credentials(context.Background(), register)
		done <- err
	}()
	select {
	case <-registerEntered:
	case <-time.After(time.Second):
		t.Fatal("registration did not start")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.Credentials(ctx, register); !errors.Is(err, context.Canceled) {
		t.Errorf("等待方 ctx 取消后 err = %v, want context.Canceled", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("登记方: %v", err)
	}
}

// TestNilDeviceManagerFailsLoudly 钉住：没有设备来源时明确报错，而不是 nil 解引用。
func TestNilDeviceManagerFailsLoudly(t *testing.T) {
	var m *DeviceManager
	if _, err := m.Credentials(context.Background(), nil); err == nil {
		t.Fatal("nil 管理器应当报错")
	}
	m.Invalidate(Device{}) // 不该 panic
}
