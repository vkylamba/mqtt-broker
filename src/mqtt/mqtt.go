package mqtt

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io/ioutil"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"mqttserver/events"
)

var MQTT_HOST string
var MQTT_PORT string
var MQTT_USER string
var MQTT_PASSWORD string

var CLIENT_HEARTBEAT_TOPIC string
var CLIENT_COMMAND_TOPIC string

const CLIENT_SYSTEM_STATUS_TOPIC_TYPE string = "status"
const CLIENT_METERS_DATA_TOPIC_TYPE string = "meters-data"
const CLIENT_SENSORS_DATA_TOPIC_TYPE string = "sensors-data"
const CLIENT_MODBUS_DATA_TOPIC_TYPE string = "modbus-data"
const CLIENT_DEVICE_PARAMS_TOPIC_TYPE string = "params"
const CLIENT_CMD_RESPONSE_TOPIC_TYPE string = "cmd-resp"
const CLIENT_CMD_REQUEST_TOPIC_TYPE string = "cmd-req"
const CLIENT_UPDATE_REQ_TOPIC_TYPE string = "update-trigger"
const CLIENT_UPDATE_RESP_TOPIC_TYPE string = "update-response"
const CLIENT_HEARTBEAT_RESP_TOPIC_TYPE string = "heartbeat"
const CLIENT_COMMAND_RESP_TOPIC_TYPE string = "command"

const MEROSS_DEVICE_DATA_TOPIC_TYPE string = "publish"

const CLIENT_COUNT_TOPIC = "$SYS/broker/clients/connected"

type JsonData map[string]interface{}
type DataTopicInfoType struct {
	TopicName    string    `json:"name"`
	LastSyncTime time.Time `json:"lastSyncTime"`
}
type DeviceInfoType struct {
	DeviceName        string              `json:"name"`
	GroupName         string              `json:"group"`
	LastSyncTime      time.Time           `json:"lastSyncTime"`
	DataTopics        []DataTopicInfoType `json:"dataTopics"`
	LatestDataByTopic map[string]JsonData `json:"latestDataByTopic"`
}

type SystemInfoType struct {
	NumberOfClients int                       `json:"clients"`
	Devices         map[string]DeviceInfoType `json:"devices"`
}

type BekenDataCollection struct {
	DeviceKey string                 `json:"deviceKey"`
	StartTime time.Time              `json:"startTime"`
	Data      map[string]interface{} `json:"data"` // dataType as key, message as value
	Mutex     sync.RWMutex           `json:"-"`
}

type BekenCollectorType struct {
	Collections map[string]*BekenDataCollection `json:"collections"` // deviceKey as key
	Mutex       sync.RWMutex                    `json:"-"`
}

var SystemInfoData SystemInfoType
var BekenCollector BekenCollectorType

var (
	eventStore   *events.Store
	eventInserts chan events.Event
	mqttClient   mqtt.Client
	replaySkips  = struct {
		sync.Mutex
		counts map[string]int
	}{counts: map[string]int{}}
)

func replayKey(topic string, payload string) string {
	return topic + "\x00" + payload
}

func markReplaySkip(topic string, payload string) {
	replaySkips.Lock()
	replaySkips.counts[replayKey(topic, payload)]++
	replaySkips.Unlock()
}

func takeReplaySkip(topic string, payload string) bool {
	key := replayKey(topic, payload)
	replaySkips.Lock()
	defer replaySkips.Unlock()
	count := replaySkips.counts[key]
	if count == 0 {
		return false
	}
	if count == 1 {
		delete(replaySkips.counts, key)
	} else {
		replaySkips.counts[key] = count - 1
	}
	return true
}

func shouldStore(topic string) bool {
	if strings.HasPrefix(topic, "$") {
		return false
	}
	if topic == CLIENT_HEARTBEAT_TOPIC || topic == CLIENT_COMMAND_TOPIC {
		return false
	}
	return true
}

func persistEvent(msg mqtt.Message) {
	if eventStore == nil || eventInserts == nil {
		return
	}
	topic := msg.Topic()
	payload := string(msg.Payload())
	if !shouldStore(topic) || takeReplaySkip(topic, payload) {
		return
	}
	select {
	case eventInserts <- events.Event{
		Topic:    topic,
		Payload:  payload,
		QoS:      msg.Qos(),
		Retained: msg.Retained(),
	}:
	default:
		log.Printf("event insert queue full, dropping %s", topic)
	}
}

func runEventWriter() {
	for event := range eventInserts {
		if err := eventStore.Insert(event); err != nil {
			log.Printf("persist event %s: %v", event.Topic, err)
		}
	}
}

func Replay(query events.Query) (int, error) {
	if eventStore == nil {
		return 0, errors.New("event store is not configured")
	}
	client := mqttClient
	if client == nil || !client.IsConnected() {
		return 0, errors.New("mqtt client is not connected")
	}
	rows, err := eventStore.List(query)
	if err != nil {
		return 0, err
	}
	go publishReplay(client, rows)
	return len(rows), nil
}

func publishReplay(client mqtt.Client, rows []events.Event) {
	for _, row := range rows {
		markReplaySkip(row.Topic, row.Payload)
		token := client.Publish(row.Topic, row.QoS, row.Retained, row.Payload)
		token.Wait()
		if token.Error() != nil {
			takeReplaySkip(row.Topic, row.Payload)
			log.Printf("replay %s: %v", row.Topic, token.Error())
			continue
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func ListEvents(query events.Query) ([]events.Event, error) {
	if eventStore == nil {
		return nil, errors.New("event store is not configured")
	}
	return eventStore.List(query)
}

var messagePubHandler mqtt.MessageHandler = func(client mqtt.Client, msg mqtt.Message) {
	messageTopic := msg.Topic()
	messagePayload := msg.Payload()

	fmt.Printf("Received message: %s from topic: %s\n", messagePayload, messageTopic)
	persistEvent(msg)

	if messageTopic == CLIENT_COUNT_TOPIC {
		SystemInfoData.NumberOfClients, _ = strconv.Atoi(string(messagePayload))
	}

	// Topic is in the following format for IoT devices:
	// /Devtest/devices/Dev-test/meters-data
	topicDataList := strings.Split(messageTopic, "/")
	topicDataLength := len(topicDataList)
	if topicDataLength > 4 {
		groupName := string(topicDataList[1])
		deviceName := string(topicDataList[3])
		topicType := string(topicDataList[4])
		deviceType := "mona"
		dataType := "none"
		if topicDataLength > 6 {
			deviceType = "esphome"
			dataType = string(topicDataList[6])
		} else if topicDataLength > 5 {
			deviceType = "beken"
			dataType = string(topicDataList[5])
		}
		if dataType != "none" {
			// For beken/esphome devices, collect data over 10 seconds period
			deviceKey := fmt.Sprintf("%s/%s", groupName, deviceName)
			messageData := string(messagePayload)
			addBekenData(deviceKey, dataType, messageData)

			// Continue with normal processing as well
			fmt.Printf("Beken/Esphome device - DataType: %s\n", dataType)
		}
		fmt.Printf("Group: %s, Device: %s, Topic: %s\n", groupName, deviceName, topicType)

		switch topicType {
		case CLIENT_SYSTEM_STATUS_TOPIC_TYPE,
			CLIENT_METERS_DATA_TOPIC_TYPE,
			CLIENT_SENSORS_DATA_TOPIC_TYPE,
			CLIENT_MODBUS_DATA_TOPIC_TYPE,
			CLIENT_DEVICE_PARAMS_TOPIC_TYPE,
			CLIENT_CMD_RESPONSE_TOPIC_TYPE,
			CLIENT_CMD_REQUEST_TOPIC_TYPE,
			CLIENT_UPDATE_REQ_TOPIC_TYPE,
			CLIENT_UPDATE_RESP_TOPIC_TYPE,
			MEROSS_DEVICE_DATA_TOPIC_TYPE,
			CLIENT_HEARTBEAT_RESP_TOPIC_TYPE,
			CLIENT_COMMAND_RESP_TOPIC_TYPE:
			device := findDevice(groupName, deviceName, topicType)
			messageData := string(messagePayload)
			var objMap = make(JsonData)
			if deviceType == "beken" || deviceType == "esphome" {
				deviceKey := fmt.Sprintf("%s/%s", groupName, deviceName)
				collection, exists := BekenCollector.Collections[deviceKey]
				if exists {
					objMap = collection.Data
				}
			}
			if err := json.Unmarshal(messagePayload, &objMap); deviceType == "mona" && err != nil {
				if topicType != "heartbeat" && topicType != "command" {
					fmt.Printf("Invalid json data: %s.\n", messageData)
				}
				objMap["time"] = messageData
				objMap["rawMessage"] = messageData
			}
			device.LatestDataByTopic[topicType] = objMap

		default:
			fmt.Printf("Unknown topic %s.\n", topicType)
		}
	}
}

var connectHandler mqtt.OnConnectHandler = func(client mqtt.Client) {
	fmt.Printf("Connected to %v:%v\n", MQTT_HOST, MQTT_PORT)
}

var connectLostHandler mqtt.ConnectionLostHandler = func(client mqtt.Client, err error) {
	fmt.Printf("Connect lost: %v\n", err)
}

func findDevice(groupName string, deviceName string, topicType string) *DeviceInfoType {
	dev := SystemInfoData.Devices[groupName+"/"+deviceName]
	dev.DeviceName = deviceName
	dev.GroupName = groupName
	dev.LastSyncTime = time.Now().UTC()
	if dev.DataTopics == nil {
		dev.DataTopics = make([]DataTopicInfoType, 0)
	}
	updateDataTopics(&dev.DataTopics, topicType)
	if dev.LatestDataByTopic == nil {
		dev.LatestDataByTopic = make(map[string]JsonData)
	}
	SystemInfoData.Devices[groupName+"/"+deviceName] = dev
	return &dev
}

func updateDataTopics(dataTopics *[]DataTopicInfoType, topicType string) {
	topicFound := false
	for idx, v := range *dataTopics {
		if v.TopicName == topicType {
			(*dataTopics)[idx].LastSyncTime = time.Now().UTC()
			topicFound = true
		}
	}
	if !topicFound {
		dataTopic := DataTopicInfoType{
			TopicName:    topicType,
			LastSyncTime: time.Now().UTC(),
		}
		*dataTopics = append(*dataTopics, dataTopic)
	}
}

func initBekenCollector() {
	BekenCollector.Collections = make(map[string]*BekenDataCollection)
}

func addBekenData(deviceKey string, dataType string, message string) {
	BekenCollector.Mutex.Lock()
	defer BekenCollector.Mutex.Unlock()

	collection, exists := BekenCollector.Collections[deviceKey]
	if !exists {
		collection = &BekenDataCollection{
			DeviceKey: deviceKey,
			StartTime: time.Now().UTC(),
			Data:      make(map[string]interface{}),
		}
		BekenCollector.Collections[deviceKey] = collection
	}

	collection.Mutex.Lock()
	collection.Data[dataType] = message
	collection.Mutex.Unlock()

	fmt.Printf("Added beken data for device %s, dataType: %s, message: %s\n", deviceKey, dataType, message)
}

func readEnvs() {
	MQTT_HOST = os.Getenv("MQTT_HOST")
	MQTT_PORT = os.Getenv("MQTT_PORT")
	MQTT_USER = os.Getenv("MQTT_USER")
	MQTT_PASSWORD = os.Getenv("MQTT_PASSWORD")

	CLIENT_HEARTBEAT_TOPIC = os.Getenv("CLIENT_HEARTBEAT_TOPIC")
	CLIENT_COMMAND_TOPIC = os.Getenv("CLIENT_COMMAND_TOPIC")

	if len(MQTT_HOST) < 5 {
		MQTT_HOST = "0.0.0.0"
	}

	if len(MQTT_PORT) < 2 {
		MQTT_PORT = "8883"
	}

	if len(CLIENT_HEARTBEAT_TOPIC) < 10 {
		CLIENT_HEARTBEAT_TOPIC = "/iotaapsys/services/heartbeat"
	}

	if len(CLIENT_COMMAND_TOPIC) < 10 {
		CLIENT_COMMAND_TOPIC = "/iotaapsys/services/command"
	}

}

func StartMqtt(finished chan bool, publishQueue chan map[string]string) {

	defer func() {
		finished <- true
	}()

	readEnvs()

	store, err := events.OpenFromEnv()
	if errors.Is(err, events.ErrNotConfigured) {
		log.Println("no Postgres or Redis event store is configured; MQTT events will not be stored or replayed")
	} else if err != nil {
		log.Fatalf("event store: %v", err)
	} else {
		eventStore = store
		eventInserts = make(chan events.Event, 1024)
		go runEventWriter()
	}

	port, err := strconv.Atoi(MQTT_PORT)
	if err != nil {
		port = 9024
	}
	opts := mqtt.NewClientOptions()
	opts.AddBroker(fmt.Sprintf("ssl://%s:%d", MQTT_HOST, port))
	opts.SetClientID("go_mqtt_client")

	if MQTT_USER != "" {
		opts.SetUsername(MQTT_USER)
		opts.SetPassword(MQTT_PASSWORD)
	}

	var tlsConfig tls.Config
	certpool := x509.NewCertPool()
	ca, err := ioutil.ReadFile("root_ca.crt")
	if err != nil {
		log.Fatalln(err.Error())
	}
	certpool.AppendCertsFromPEM(ca)
	tlsConfig.RootCAs = certpool
	tlsConfig.InsecureSkipVerify = true
	// tlsConfig.VerifyConnection = nil

	opts.SetTLSConfig(&tlsConfig)

	opts.SetDefaultPublishHandler(messagePubHandler)
	opts.OnConnect = connectHandler
	opts.OnConnectionLost = connectLostHandler
	client := mqtt.NewClient(opts)
	if token := client.Connect(); token.Wait() && token.Error() != nil {
		panic(token.Error())
	}
	mqttClient = client

	opts.TLSConfig.InsecureSkipVerify = true

	SystemInfoData.Devices = make(map[string]DeviceInfoType)
	initBekenCollector()

	subscribeAllTopics(client)
	subscribeActiveClientsTopic(client)
	go publishHeartbeat(client, finished)
	go checkAndPublishCommands(client, finished)
	go publish(client, publishQueue, finished)

	// Wait for the go routines to finish
	<-finished
	client.Disconnect(250)
}

func publishHeartbeat(client mqtt.Client, finished chan bool) {
	defer func() {
		finished <- true
	}()

	for {
		timeNow := time.Now()
		text := fmt.Sprintf("epoch_ms %v ", timeNow.UnixMilli())
		token := client.Publish(CLIENT_HEARTBEAT_TOPIC, 0, false, text)
		token.Wait()
		time.Sleep(10 * time.Second)
	}
}

func checkAndPublishCommands(client mqtt.Client, finished chan bool) {
	defer func() {
		finished <- true
	}()

	for {
		timeNow := time.Now()
		text := fmt.Sprintf("command %v", timeNow.UnixMilli())
		token := client.Publish(CLIENT_COMMAND_TOPIC, 2, false, text)
		token.Wait()
		time.Sleep(10 * time.Second)
	}
}

func subscribeAllTopics(client mqtt.Client) {
	topic := "#"
	token := client.Subscribe(topic, 1, nil)
	token.Wait()
	fmt.Printf("Subscribed to topic: %s\n", topic)
}

func subscribeActiveClientsTopic(client mqtt.Client) {
	topic := CLIENT_COUNT_TOPIC
	token := client.Subscribe(topic, 1, nil)
	token.Wait()
	fmt.Printf("Subscribed to topic: %s\n", topic)
}

func publish(client mqtt.Client, publishQueue chan map[string]string, finished chan bool) {

	defer func() {
		finished <- true
	}()

	for {
		jsonData := <-publishQueue
		fmt.Printf("Publishing to mqtt: %s, %v\n", jsonData["topicName"], jsonData["message"])
		if len(jsonData["topicName"]) > 0 {
			token := client.Publish(jsonData["topicName"], 2, false, jsonData["message"])
			token.Wait()
		}
		time.Sleep(1 * time.Second)
	}
}
