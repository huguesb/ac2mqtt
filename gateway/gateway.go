package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/huguesb/ac2mqtt/config"
	"github.com/huguesb/ble"
	"github.com/huguesb/ble/linux"
	"github.com/huguesb/ble/linux/hci/cmd"
	log "github.com/sirupsen/logrus"
)

type mqttPub struct {
	topic   string
	payload []byte
	retain  bool
}

type mqttState struct {
	c   mqtt.Client
	snd chan mqttPub
	rcv chan mqtt.Message
}

const (
	mqttSubscribeTimeout = 10 * time.Second
	mqttMaxRetryDelay    = 10 * time.Second
)

// hassOnlineDelay is how long to wait after HomeAssistant comes online before
// re-sending everything, to give it time to subscribe to the relevant topics
var hassOnlineDelay = 2 * time.Second

type Gateway struct {
	config config.Config

	ble *linux.Device

	ticker *time.Ticker

	mqtt atomic.Pointer[mqttState]

	devicesMu sync.Mutex // protects devices
	devices   map[string]*ACDevice

	// held while publishing the device list, so that the last (retained) list
	// always reflects the latest state
	deviceListMu sync.Mutex
}

var GenericAccessUUID = ble.MustParse("1800")
var DeviceInformationUUID = ble.MustParse("180a")
var ACInfinitySvcUUID = ble.MustParse("70D51000-2C7F-4E75-AE8A-D758951CE4E0")

// var ACInfinityNotifyUUID = ble.MustParse("70D51002-2C7F-4E75-AE8A-D758951CE4E0")
var ACInfinityWriteUUID = ble.MustParse("70D51001-2C7F-4E75-AE8A-D758951CE4E0")

var charMap = map[string]map[string]string{
	GenericAccessUUID.String(): {
		"2a00": "Device Name",
	},
	DeviceInformationUUID.String(): {
		"2a24": "Model Number",
		"2a25": "Serial Number",
		"2a26": "Firmware Version",
		"2a27": "Hardware Version",
		"2a28": "Software Version",
		"2a29": "Manufacturer",
	},
}

func NewGateway(config config.Config) *Gateway {
	g := new(Gateway)
	g.config = config
	g.devices = make(map[string]*ACDevice)
	return g
}

func mqttOptions(conf *config.MQTT) *mqtt.ClientOptions {
	address := conf.BrokerAddress
	if address == "" {
		address = "localhost"
	}
	port := conf.BrokerPort
	if port == 0 {
		port = 1883
	}
	server := conf.BrokerUrl
	if server == "" {
		server = fmt.Sprintf("tcp://%s:%d", address, port)
	}
	clientID := conf.ClientID
	if clientID == "" {
		clientID = "ac2mqtt"
	}
	opts := mqtt.NewClientOptions()
	opts.SetCleanSession(false)
	opts.AddBroker(server)
	opts.SetClientID(clientID)
	opts.SetUsername(conf.Username)
	opts.SetPassword(conf.Password)
	opts.SetKeepAlive(10 * time.Second)
	opts.SetAutoReconnect(true)
	opts.SetMaxReconnectInterval(10 * time.Second)
	opts.SetWill(conf.TopicPrefix+"/status", "offline", 0, true)
	return opts
}

func (g *Gateway) Start() context.Context {
	ctx, _ := context.WithCancel(context.Background())
	if g.config.MQTT != nil && (g.config.MQTT.Enabled == nil || *g.config.MQTT.Enabled) {
		go g.mqttRetryLoop(ctx)
	} else {
		log.Warn("MQTT is not configured, check the config")
	}

	if !g.withHass() {
		log.Info("HomeAssistant discovery disabled")
	}

	go g.bleRetryLoop(ctx)

	if g.config.MQTT.RefreshPeriod != nil {
		g.ticker = time.NewTicker(*g.config.MQTT.RefreshPeriod)
		go g.periodicStateDumper(ctx)
	}

	return ctx
}

func (g *Gateway) bleRetryLoop(ctx context.Context) {
	delay := 10 * time.Millisecond
	for {
		device, err := linux.NewDeviceWithName("default",
			ble.OptDeviceID(g.config.HciIndex),
			ble.OptScanParams(cmd.LESetScanParameters{
				LEScanType:     0, // passive scan
				LEScanInterval: 1000,
			}))
		if err != nil {
			log.WithError(err).Error(fmt.Sprintf("BLE scan failed. Retrying in %v", delay))
			time.Sleep(delay)
			if delay*2 < time.Minute {
				delay = delay * 2
			}
			continue
		}
		delay = 10 * time.Millisecond
		ble.SetDefaultDevice(device)
		g.ble = device
		if err = ble.Scan(ctx, true, g.HandleAdvertisement, nil); err == nil {
			break
		}
		log.WithError(err).Error("BLE scan failed. Retrying...")
		// reset device list if needed
		g.devicesMu.Lock()
		reset := len(g.devices) > 0
		g.devices = make(map[string]*ACDevice)
		g.devicesMu.Unlock()
		if reset {
			g.publishDeviceList()
		}
		device.Stop()
	}
}

// mqttRetryLoop retries until the first successful connection. From then on, the
// mqtt client reconnects by itself, and onMqttConnect runs on every connection.
func (g *Gateway) mqttRetryLoop(ctx context.Context) {
	delay := 100 * time.Millisecond
	for {
		err := g.mqttConnect()
		if err == nil {
			return
		}
		log.WithError(err).Error(fmt.Sprintf("mqtt connection failed. Retrying in %v", delay))
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return
		}
		delay *= 2
		if delay > mqttMaxRetryDelay {
			delay = mqttMaxRetryDelay
		}
	}
}

func (g *Gateway) mqttConnect() error {
	s := &mqttState{
		snd: make(chan mqttPub, 100),
		rcv: make(chan mqtt.Message, 100),
	}

	opts := mqttOptions(g.config.MQTT)
	opts.SetOnConnectHandler(func(mqtt.Client) { g.onMqttConnect(s) })
	opts.SetConnectionLostHandler(func(_ mqtt.Client, err error) {
		log.WithError(err).Warn("mqtt connection lost, reconnecting")
	})
	s.c = mqtt.NewClient(opts)
	if token := s.c.Connect(); token.Wait() && token.Error() != nil {
		return token.Error()
	}

	go g.mqttPublisher(s)
	go g.mqttReceiver(s)
	return nil
}

// onMqttConnect runs in its own goroutine after every successful connection,
// including automatic reconnections. The broker may have restarted and lost
// everything we told it, so subscribe and publish everything again.
func (g *Gateway) onMqttConnect(s *mqttState) {
	log.Info("mqtt connected")
	g.mqtt.Store(s)

	// wildcard subscribe to command topics
	mqttSubscribe(s.c, g.config.MQTT.TopicPrefix+"/+/set/+", g.onCommandMessage)

	if g.withHass() {
		// subscribe to homeassistant status channel to automatically re-publish state
		ha_lwt_topic := "homeassistant/status"
		if g.config.HomeAssistant.LWTTopic != nil {
			ha_lwt_topic = *g.config.HomeAssistant.LWTTopic
		}
		mqttSubscribe(s.c, ha_lwt_topic, g.onHassStatus)
	}

	g.refresh()
}

func mqttSubscribe(c mqtt.Client, topic string, handler mqtt.MessageHandler) {
	token := c.Subscribe(topic, 0, handler)
	// NB: the token never completes if the connection drops before the broker
	// replies. That's fine: we'll subscribe again on the next connection.
	if !token.WaitTimeout(mqttSubscribeTimeout) {
		log.Warn("Timed out subscribing to ", topic)
	} else if token.Error() != nil {
		log.WithError(token.Error()).Warn("Failed to subscribe to ", topic)
	}
}

// deviceList returns a snapshot of the connected devices
func (g *Gateway) deviceList() []*ACDevice {
	g.devicesMu.Lock()
	defer g.devicesMu.Unlock()
	devices := make([]*ACDevice, 0, len(g.devices))
	for _, c := range g.devices {
		devices = append(devices, c)
	}
	return devices
}

func (g *Gateway) periodicStateDumper(ctx context.Context) {
	for {
		select {
		case <-g.ticker.C:
			for _, c := range g.deviceList() {
				c.sendStateDump()
			}
		case <-ctx.Done():
			return
		}
	}
}

func (g *Gateway) mqttPublisher(s *mqttState) {
	// serialize emission of mqtt messages via a single goroutine
	for {
		p := <-s.snd
		log.Debug("mqtt pub: ", p.topic, " ", string(p.payload))
		token := s.c.Publish(p.topic, 0, p.retain, p.payload)
		if token.Wait() && token.Error() != nil {
			// the client reconnects by itself, and onMqttConnect re-sends everything
			log.WithError(token.Error()).Warn("Failed to publish to ", p.topic)
		}
	}
}

func (g *Gateway) mqttReceiver(s *mqttState) {
	// serialize handling of incoming mqtt messages in a single goroutine
	for {
		msg := <-s.rcv
		t := msg.Topic()
		log.Debug("mqtt cmd: ", t, msg.Payload())
		if !strings.HasPrefix(t, g.config.MQTT.TopicPrefix) {
			log.Warn("Unexpected message: topic=", t, " payload=", msg.Payload())
			continue
		}
		path := strings.SplitN(t[len(g.config.MQTT.TopicPrefix)+1:], "/", 2)
		id_and_maybe_port, cmd := path[0], path[1]
		id_parts := strings.SplitN(id_and_maybe_port, "-", 2)
		id := id_parts[0]
		g.devicesMu.Lock()
		c, present := g.devices[id]
		g.devicesMu.Unlock()
		if !present {
			log.Debug("Discard message for unknown device: ", id)
			continue
		}

		c.onCommandMessage(id_and_maybe_port, cmd, msg.Payload())
	}
}

func (g *Gateway) publish(topic string, d interface{}) {
	g.publishWithRetention(topic, false, d)
}

func (g *Gateway) publishWithRetention(topic string, retain bool, d interface{}) {
	s := g.mqtt.Load()
	if s == nil {
		return
	}
	var payload []byte

	switch v := d.(type) {
	case string:
		payload = []byte(v)
	case []byte:
		payload = v
	default:
		if enc, err := json.Marshal(d); err != nil {
			panic(err)
		} else {
			payload = enc
		}
	}

	s.snd <- mqttPub{topic: topic, payload: payload, retain: retain}
}

func (g *Gateway) withHass() bool {
	return g.config.HomeAssistant != nil && (g.config.HomeAssistant.Enabled != nil &&
		*g.config.HomeAssistant.Enabled)
}

func (g *Gateway) onHassStatus(client mqtt.Client, msg mqtt.Message) {
	log.Info("hass status: ", msg.Payload())

	if string(msg.Payload()) == "online" {
		// home assistant instance came online: re-send everything
		time.AfterFunc(hassOnlineDelay, g.refresh)
	}
}

// refresh publishes everything subscribers need to know about: discovery
// messages, device state, and availability
func (g *Gateway) refresh() {
	for _, c := range g.deviceList() {
		c.sendHassDiscoveryMessage()
	}
	// HomeAssistant sometimes doesn't respect the retained value on restart ?!?
	// NB: entities are only available if both of these say so
	g.publishWithRetention(g.config.MQTT.TopicPrefix+"/status", true, "online")
	g.publishDeviceList()
}

func (g *Gateway) onCommandMessage(client mqtt.Client, msg mqtt.Message) {
	s := g.mqtt.Load()
	if s == nil {
		return
	}
	s.rcv <- msg
}

func (g *Gateway) HandleAdvertisement(adv ble.Advertisement) {
	data := adv.ManufacturerData()
	// official AC infinity app filters by a 16bit id attached to the BLE
	// manufacturer data field. Our BLE library doesn't extract it for us
	// and instead leaves it at the start of the byte array
	// Official Android App only recognizes two valid length for advertisement
	// packets, so we do the same filtering for robustness
	// NB: could also filter by manufacturer MAC prefix: "34:85:18"
	if (len(data) == 19 || len(data) == 29) &&
		data[0] == 0x02 && data[1] == 0x09 {
		log.WithFields(log.Fields{
			"mac":  strings.ToUpper(adv.Addr().String()),
			"rssi": adv.RSSI(),
			"conn": adv.Connectable(),
			"data": fmt.Sprintf("%X", data),
		}).Debug("New AC Infinity device")
		// NB: filter out the manufacturer 16bit id from scan data
		go g.onNewDevice(adv.Addr(), data[2:])
	}
}

func (g *Gateway) onNewDevice(addr ble.Addr, scanData []byte) {
	mac := addr.String()
	client, err := ble.Dial(context.Background(), addr)
	if err != nil {
		log.WithError(err).Warn("Can't connect to device ", mac)
		return
	}

	log.Trace("connected ", mac)

	// same as AC infinity Android app...
	_, err = client.ExchangeMTU(247)
	if err != nil {
		log.WithError(err).Warn("Can't exchange MTU with ", mac)
		return
	}
	log.Trace("mtu exchanged ", mac)

	// NB: this is responsible for creating BLE subscribe
	c := NewACDevice(g, client, scanData)
	if c == nil {
		return
	}
	g.devicesMu.Lock()
	g.devices[c.id] = c
	g.devicesMu.Unlock()

	c.sendHassDiscoveryMessage()

	g.publishDeviceList()

	// NB: block this goroutine until the BLE client disconnects
	<-c.c.Disconnected()
	log.Info("disconnected ", c.id, " ", mac)
	g.devicesMu.Lock()
	// don't remove a newer connection to the same device
	if g.devices[c.id] == c {
		delete(g.devices, c.id)
	}
	g.devicesMu.Unlock()

	g.publishDeviceList()
}

func (g *Gateway) publishDeviceList() {
	g.deviceListMu.Lock()
	defer g.deviceListMu.Unlock()
	devices := make(map[string]interface{})
	for _, c := range g.deviceList() {
		devices[c.id] = map[string]interface{}{}
	}
	g.publishWithRetention(g.config.MQTT.TopicPrefix+"/devices", true, devices)
}
