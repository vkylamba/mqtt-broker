package api

import (
	"fmt"
	"mqttserver/events"
	"mqttserver/mqtt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/gin-gonic/gin"
)

var API_HOST string
var API_PORT string
var BASIC_AUTH_USER string
var BASIC_AUTH_PASSWORD string

type MessageData struct {
	TopicName string `json:"topic"`
	Message   string `json:"message"`
}

type ReplayRequest struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Topic string `json:"topic"`
	Limit int    `json:"limit"`
}

func readEnvs() {
	API_HOST = os.Getenv("API_HOST")
	API_PORT = os.Getenv("API_PORT")
	BASIC_AUTH_USER = os.Getenv("BASIC_AUTH_USER")
	BASIC_AUTH_PASSWORD = os.Getenv("BASIC_AUTH_PASSWORD")

	if API_HOST == "" {
		API_HOST = "0.0.0.0"
	}

	if API_PORT == "" {
		API_PORT = "8000"
	}

	if BASIC_AUTH_USER == "" {
		BASIC_AUTH_USER = "admin"
	}

	if BASIC_AUTH_PASSWORD == "" {
		BASIC_AUTH_PASSWORD = "admin"
	}
}

// getClients responds with the list of all clients as JSON.
func getClients(c *gin.Context) {
	c.IndentedJSON(http.StatusOK, mqtt.SystemInfoData)
}

// publishMqtt publish to the provided mqtt topic with given data
func publishMqtt(publishQueue chan map[string]string) func(c *gin.Context) {
	return func(c *gin.Context) {
		var messageData MessageData
		c.BindJSON(&messageData)
		mqttData := make(map[string]string)
		mqttData["topicName"] = messageData.TopicName
		mqttData["message"] = messageData.Message
		publishQueue <- mqttData
		c.String(http.StatusOK, messageData.TopicName)
	}
}

func eventQuery(fromRaw string, toRaw string, topic string, limit int, defaultLimit int) (events.Query, error) {
	query := events.Query{Topic: topic, Limit: limit, DefaultMax: defaultLimit}
	if fromRaw != "" {
		from, err := time.Parse(time.RFC3339, fromRaw)
		if err != nil {
			return query, fmt.Errorf("from must be RFC3339")
		}
		query.From = &from
	}
	if toRaw != "" {
		to, err := time.Parse(time.RFC3339, toRaw)
		if err != nil {
			return query, fmt.Errorf("to must be RFC3339")
		}
		query.To = &to
	}
	return query, nil
}

func listEvents(c *gin.Context) {
	limit, err := events.ParseLimit(c.Query("limit"), 100)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	query, err := eventQuery(c.Query("from"), c.Query("to"), c.Query("topic"), limit, 100)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	rows, err := mqtt.ListEvents(query)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, rows)
}

func replayEvents(c *gin.Context) {
	var request ReplayRequest
	if err := c.BindJSON(&request); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	query, err := eventQuery(request.From, request.To, request.Topic, request.Limit, 1000)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	queued, err := mqtt.Replay(query)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"queued": queued})
}

func dashboardFile() string {
	candidates := []string{
		"/app/static/ui/index.html",
		"/opt/emqx/static/ui/index.html",
		"static/ui/index.html",
		"src/static/ui/index.html",
		"../static/ui/index.html",
	}
	if executable, err := os.Executable(); err == nil {
		candidates = append([]string{filepath.Join(filepath.Dir(executable), "static/ui/index.html")}, candidates...)
	}
	for _, candidate := range candidates {
		info, err := os.Stat(candidate)
		if err == nil && !info.IsDir() {
			return candidate
		}
	}
	return ""
}

func dashboard(c *gin.Context) {
	path := dashboardFile()
	if path == "" {
		c.String(http.StatusNotFound, "dashboard file not found")
		return
	}
	c.File(path)
}

func StartServer(finished chan bool, publishQueue chan map[string]string) {
	readEnvs()
	router := gin.Default()

	authorized := router.Group("/", gin.BasicAuth(gin.Accounts{
		BASIC_AUTH_USER: BASIC_AUTH_PASSWORD,
	}))

	authorized.GET("/", dashboard)
	authorized.GET("/clients", getClients)
	authorized.POST("/publish/", publishMqtt(publishQueue))
	authorized.GET("/events", listEvents)
	authorized.POST("/replay", replayEvents)

	router.Run(fmt.Sprintf("%v:%v", API_HOST, API_PORT))
	finished <- true
}
