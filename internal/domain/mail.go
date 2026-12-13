package domain

import (
	"errors"
	"net/mail"
	"strconv"
	"strings"
	"time"
)

// A mailbox is a single bare address. Envelope and header fields never accept
// display names, comments, address lists or embedded line breaks.
func Mailbox(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	addr, err := mail.ParseAddress(value)
	if err != nil || addr.Address != value || strings.ContainsAny(value, "\r\n") || len(value) > 254 {
		return "", errors.New("invalid email address")
	}
	return value, nil
}

const (
	MailHardware     = "hardware"
	MailTemperature  = "temperature"
	MailOffline      = "nodeOffline"
	MailDigest       = "clusterDigest"
	MailStorage      = "storageLow"
	MailScheduling   = "scheduling"
	MailBilling      = "monthlyBill"
	MailActivation   = "activation"
	MailAnnouncement = "announcement"
	MailVerify       = "verify"
	MailReset        = "reset"
)

type MailTemplate struct {
	Name            string   `json:"name,omitempty"`
	Trigger         string   `json:"trigger,omitempty"`
	GroupIDs        []string `json:"groupIds,omitempty"`
	TemperatureC    int      `json:"temperatureC,omitempty"`
	DurationMinutes int      `json:"durationMinutes,omitempty"`
	FreePercent     int      `json:"freePercent,omitempty"`
	Enabled         bool     `json:"enabled"`
	Subject         string   `json:"subject"`
	Body            string   `json:"body"`
}
type MailSettings struct {
	Revision           uint64                  `json:"revision"`
	Enabled            bool                    `json:"enabled"`
	Host               string                  `json:"host"`
	Port               int                     `json:"port"`
	TLSMode            string                  `json:"tlsMode"`
	Username           string                  `json:"username"`
	HasPassword        bool                    `json:"hasPassword"`
	From               string                  `json:"from"`
	AdminEmail         string                  `json:"adminEmail"`
	StorageFreePercent int                     `json:"storageFreePercent"`
	Templates          map[string]MailTemplate `json:"templates"`
}

func DefaultMailSettings() MailSettings {
	templates := map[string]MailTemplate{
		MailHardware:     {Subject: "[XIRANG] 硬件故障 · {node}", Body: "节点 {node} 上报硬件错误。\n{message}\n请检查节点的硬件事件记录。"},
		MailTemperature:  {TemperatureC: 90, DurationMinutes: 15, Subject: "[XIRANG] 持续高温 · {node}", Body: "节点 {node} 的 {sensor} 温度已持续 {duration} 分钟高于 {threshold} °C，最近一次采样为 {temperature} °C。请检查该节点的散热和负载。"},
		MailOffline:      {DurationMinutes: 5, Subject: "[XIRANG] 节点离线 · {node}", Body: "节点 {node} 已超过 {duration} 分钟没有心跳。最近心跳为 {lastSeen}。请检查主机和网络连接。"},
		MailDigest:       {Subject: "[XIRANG] 集群每日简报 · {date}", Body: "截至 {date}，集群共 {nodes} 台节点，其中 {ready} 台处于就绪状态。"},
		MailStorage:      {Subject: "[XIRANG] 存储容量告警 · {space}", Body: "存储告警对象：{space}。\n{message}\n请检查用量并预留空间。"},
		MailScheduling:   {Subject: "[XIRANG] 调度异常 · {job}", Body: "作业 {job} 的状态为 {status}。\n{message}\n请在作业调度中查看详情。"},
		MailBilling:      {Subject: "[XIRANG] {month} 月度账单", Body: "{name}，你好。\n{month} 的已核算费用为 {amount} {currency}。\n{note}"},
		MailActivation:   {Subject: "[XIRANG] 欢迎加入，{name}", Body: "欢迎，{name}！你的计算账户已开通。请使用此账户登录集群控制台，查看可用资源并开始提交作业。"},
		MailAnnouncement: {Subject: "[XIRANG] 管理员公告 · {title}", Body: "{name}，你好。\n\n{message}"},
	}
	return MailSettings{Port: 587, TLSMode: "starttls", StorageFreePercent: 10, Templates: templates}
}

// Internal delivery records are kept in the protected controller database.
type MailDelivery struct {
	RuleID                                    string
	Fields                                    map[string]string
	Generation                                uint64
	ID, Kind, UserID, Address, Title, Message string
	Created, Expires, Next                    time.Time
	Attempts                                  int
}

// MailFailure contains only an application-defined stage and an optional SMTP
// reply code. The relay's free-form reply is deliberately never persisted.
type MailFailure struct {
	Stage    string `json:"stage"`
	SMTPCode int    `json:"smtpCode,omitempty"`
}

func (f *MailFailure) Error() string {
	if f.SMTPCode != 0 {
		return "SMTP " + f.Stage + " (" + strconv.Itoa(f.SMTPCode) + ")"
	}
	return "SMTP " + f.Stage
}

type MailStatus struct {
	LastFailureDetail *MailFailure `json:"lastFailureDetail,omitempty"`
	Queued            int          `json:"queued"`
	Retrying          int          `json:"retrying"`
	LastAccepted      *time.Time   `json:"lastAccepted,omitempty"`
	LastFailure       *time.Time   `json:"lastFailure,omitempty"`
}

func (t MailTemplate) Event(id string) string {
	if t.Trigger != "" {
		return t.Trigger
	}
	return id
}

func (s MailSettings) EnabledFor(event string) bool {
	for id, t := range s.Templates {
		if t.Enabled && t.Event(id) == event {
			return true
		}
	}
	return false
}

func MailForAccount(kind string) bool {
	return kind == MailBilling || kind == MailActivation || kind == MailAnnouncement
}

// Named fields come from the triggering event; title, name and message are common to every rule.
var MailFields = map[string][]string{
	MailHardware: {"node"}, MailTemperature: {"node", "sensor", "duration", "threshold", "temperature"},
	MailOffline: {"node", "duration", "lastSeen"}, MailDigest: {"date", "nodes", "ready"}, MailStorage: {"space"},
	MailScheduling: {"job", "status"}, MailBilling: {"month", "amount", "currency", "note"}, MailActivation: {}, MailAnnouncement: {},
}

// RuleID selects one rule after its configurable threshold has been evaluated.
type MailEventData struct {
	Revision uint64
	RuleID   string
	Fields   map[string]string
}
