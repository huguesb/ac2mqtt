package gateway

import (
	"net"
	"strings"
	"testing"
	"time"

	"github.com/eclipse/paho.mqtt.golang/packets"
	"github.com/huguesb/ac2mqtt/config"
	"golang.betakappaphi.com/ble"
)

// fakeBroker accepts one connection at a time, keeps no session, and reports
// the packets it receives
type fakeBroker struct {
	t    *testing.T
	l    net.Listener
	conn chan net.Conn
	subs chan string
	pubs chan *packets.PublishPacket
}

func newFakeBroker(t *testing.T) *fakeBroker {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	b := &fakeBroker{
		t:    t,
		l:    l,
		conn: make(chan net.Conn, 10),
		subs: make(chan string, 1000),
		pubs: make(chan *packets.PublishPacket, 1000),
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			b.serve(c)
		}
	}()
	return b
}

func (b *fakeBroker) serve(c net.Conn) {
	defer c.Close()
	for {
		p, err := packets.ReadPacket(c)
		if err != nil {
			return
		}
		switch p := p.(type) {
		case *packets.ConnectPacket:
			packets.NewControlPacket(packets.Connack).Write(c)
			b.conn <- c
		case *packets.SubscribePacket:
			ack := packets.NewControlPacket(packets.Suback).(*packets.SubackPacket)
			ack.MessageID = p.MessageID
			ack.ReturnCodes = p.Qoss
			ack.Write(c)
			for _, topic := range p.Topics {
				b.subs <- topic
			}
		case *packets.PublishPacket:
			b.pubs <- p
		case *packets.PingreqPacket:
			packets.NewControlPacket(packets.Pingresp).Write(c)
		}
	}
}

func (b *fakeBroker) waitConn() net.Conn {
	b.t.Helper()
	select {
	case c := <-b.conn:
		return c
	case <-time.After(5 * time.Second):
		b.t.Fatal("no connection")
		return nil
	}
}

func (b *fakeBroker) expectSubs(topics ...string) {
	b.t.Helper()
	for _, want := range topics {
		select {
		case got := <-b.subs:
			if got != want {
				b.t.Fatalf("subscribed to %q, want %q", got, want)
			}
		case <-time.After(5 * time.Second):
			b.t.Fatalf("no subscription to %q", want)
		}
	}
}

// expectRefresh waits for every message of a full refresh, all retained
func (b *fakeBroker) expectRefresh() {
	b.t.Helper()
	want := map[string]string{
		"homeassistant/sensor/aabb-tmp/config": "",
		"homeassistant/sensor/aabb-hum/config": "",
		"homeassistant/sensor/aabb-vpd/config": "",
		"homeassistant/fan/aabb/config":        "",
		"ac2mqtt/status":                       "online",
		"ac2mqtt/devices":                      `{"aabb":{}}`,
	}
	timeout := time.After(5 * time.Second)
	for len(want) > 0 {
		select {
		case p := <-b.pubs:
			payload, ok := want[p.TopicName]
			if !ok {
				b.t.Fatalf("unexpected message on %q", p.TopicName)
			}
			if !p.Retain {
				b.t.Errorf("message on %q is not retained", p.TopicName)
			}
			if payload != "" && string(p.Payload) != payload {
				b.t.Errorf("%q: got %s, want %s", p.TopicName, p.Payload, payload)
			}
			delete(want, p.TopicName)
		case <-timeout:
			b.t.Fatalf("missing messages: %v", want)
		}
	}
}

func send(t *testing.T, c net.Conn, topic, payload string) {
	t.Helper()
	p := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	p.TopicName = topic
	p.Payload = []byte(payload)
	if err := p.Write(c); err != nil {
		t.Fatal(err)
	}
}

type fakeBLE struct {
	ble.Client
	writes chan []byte
}

func (f *fakeBLE) WriteCharacteristic(_ *ble.Characteristic, d []byte, _ bool) error {
	f.writes <- d
	return nil
}

func startTestGateway(t *testing.T) (*fakeBroker, *fakeBLE) {
	old := hassOnlineDelay
	hassOnlineDelay = 10 * time.Millisecond
	t.Cleanup(func() { hassOnlineDelay = old })

	b := newFakeBroker(t)
	g := NewGateway(config.Config{
		MQTT: &config.MQTT{
			BrokerUrl:   "tcp://" + b.l.Addr().String(),
			TopicPrefix: "ac2mqtt",
		},
		HomeAssistant: &config.HomeAssistant{Enabled: Ptr(true)},
	})
	f := &fakeBLE{writes: make(chan []byte, 10)}
	g.devices["aabb"] = &ACDevice{gw: g, id: "aabb", c: f, Type: 1}
	if err := g.mqttConnect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.mqtt.Load().c.Disconnect(0) })
	return b, f
}

func TestReconnectRepeatsSetup(t *testing.T) {
	b, f := startTestGateway(t)
	c := b.waitConn()
	b.expectSubs("ac2mqtt/+/set/+", "homeassistant/status")
	b.expectRefresh()

	c.Close()
	c = b.waitConn()
	b.expectSubs("ac2mqtt/+/set/+", "homeassistant/status")
	b.expectRefresh()

	// each command must be handled exactly once after re-subscribing
	send(t, c, "ac2mqtt/aabb/set/on", "ON")
	select {
	case <-f.writes:
	case <-time.After(5 * time.Second):
		t.Fatal("command not handled after reconnecting")
	}
	select {
	case <-f.writes:
		t.Fatal("command handled twice")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestHassOnlineTriggersRefresh(t *testing.T) {
	b, _ := startTestGateway(t)
	c := b.waitConn()
	b.expectSubs("ac2mqtt/+/set/+", "homeassistant/status")
	b.expectRefresh()

	send(t, c, "homeassistant/status", "online")
	b.expectRefresh()
}

func TestUnknownDeviceDoesNotStopCommands(t *testing.T) {
	b, f := startTestGateway(t)
	c := b.waitConn()
	b.expectSubs("ac2mqtt/+/set/+", "homeassistant/status")

	send(t, c, "ac2mqtt/unknown/set/on", "ON")
	send(t, c, "ac2mqtt/aabb/set/on", "ON")
	select {
	case <-f.writes:
	case <-time.After(5 * time.Second):
		t.Fatal("command not handled after one for an unknown device")
	}
}

func TestClearFanConfigIsRetained(t *testing.T) {
	g := NewGateway(config.Config{
		MQTT:          &config.MQTT{TopicPrefix: "ac2mqtt"},
		HomeAssistant: &config.HomeAssistant{Enabled: Ptr(true)},
	})
	s := &mqttState{snd: make(chan mqttPub, 1)}
	g.mqtt.Store(s)
	(&ACDevice{gw: g, id: "aabb"}).clearFanConfig("aabb-1")
	p := <-s.snd
	if !p.retain || len(p.payload) != 0 || !strings.HasSuffix(p.topic, "/aabb-1/config") {
		t.Errorf("unexpected message: %+v", p)
	}
}
