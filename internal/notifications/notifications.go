// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package notifications

import (
	"fmt"
	"strings"

	"github.com/nicholas-fedor/shoutrrr"
	"github.com/nicholas-fedor/shoutrrr/pkg/router"
	"github.com/nicholas-fedor/shoutrrr/pkg/types"
	"github.com/rs/zerolog/log"

	"github.com/autobrr/netronome/internal/database"
)

type Notifier struct {
	db       database.NotificationService
	router   *router.ServiceRouter
	ntfyURLs []string
}

// NewNotifier creates a new notifier with database support
func NewNotifier(db database.NotificationService) (*Notifier, error) {
	return &Notifier{
		db: db,
	}, nil
}

// NewNotifierFromURLs creates a temporary notifier for testing
func NewNotifierFromURLs(urls []string) (*Notifier, error) {
	if len(urls) == 0 {
		return &Notifier{}, nil
	}

	notifier := &Notifier{}

	// Separate ntfy URLs from other URLs since we handle ntfy directly
	var shoutrrrURLs []string
	for _, u := range urls {
		if isNtfyURL(u) {
			notifier.ntfyURLs = append(notifier.ntfyURLs, u)
		} else {
			shoutrrrURLs = append(shoutrrrURLs, u)
		}
	}

	if len(shoutrrrURLs) > 0 {
		r, err := createSender(shoutrrrURLs...)
		if err != nil {
			return nil, fmt.Errorf("failed to create shoutrrr router: %w", err)
		}
		notifier.router = r
	}

	return notifier, nil
}

// createSender builds a shoutrrr router that uses the shared HTTP client.
// Without this client, shoutrrr uses a default 10s timeout for each service.
func createSender(rawURLs ...string) (*router.ServiceRouter, error) {
	return shoutrrr.CreateSenderWithOptions(types.SenderOptions{HTTPClient: notificationHTTPClient}, rawURLs...)
}

// ValidateNotificationURL validates a single notification URL without attempting to send.
// Used by API handlers to reject obvious configuration errors early.
func ValidateNotificationURL(rawURL string) error {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return fmt.Errorf("notification URL is empty")
	}

	// We handle ntfy separately; validate that the URL contains a topic and host.
	if isNtfyURL(rawURL) {
		_, err := parseNtfyURL(rawURL)
		return err
	}

	// Initialize the service directly, not through CreateSender. CreateSender
	// wraps each failure as "<scheme>: failed to initialize service", which
	// hides the cause. Its error text also contains the raw URL with the
	// credentials.
	var r router.ServiceRouter
	scheme, serviceURL, err := r.ExtractServiceName(rawURL)
	if err != nil {
		return fmt.Errorf("invalid notification URL format")
	}

	service, err := r.NewService(scheme)
	if err != nil {
		return err
	}

	if serviceURL.Scheme != scheme {
		custom, ok := service.(types.CustomURLService)
		if !ok {
			return fmt.Errorf("custom URLs are not supported by the %s service", scheme)
		}
		if serviceURL, err = custom.GetServiceURLFromCustom(serviceURL); err != nil {
			return fmt.Errorf("invalid custom %s URL", scheme)
		}
	}

	if err := service.Initialize(serviceURL, nil); err != nil {
		return fmt.Errorf("%s: %w", scheme, err)
	}

	return nil
}

// getThresholdForEvent retrieves the threshold value for a specific event from the database
func (n *Notifier) getThresholdForEvent(category, eventType string) *float64 {
	if n.db == nil {
		return nil
	}

	// Get enabled rules for this event
	rules, err := n.db.GetEnabledRulesForEvent(category, eventType)
	if err != nil {
		log.Error().Err(err).Str("category", category).Str("eventType", eventType).Msg("Failed to get notification rules for threshold")
		return nil
	}

	// Return the first enabled rule's threshold value
	for _, rule := range rules {
		if rule.ThresholdValue != nil {
			return rule.ThresholdValue
		}
	}

	return nil
}

// notificationTitle builds the shoutrrr notification title from a category.
func notificationTitle(category string) string {
	switch category {
	case "":
		return "Netronome"
	case database.NotificationCategoryPacketLoss:
		return "Netronome: Packet Loss"
	case database.NotificationCategoryDNS:
		return "Netronome: DNS"
	default:
		return "Netronome: " + strings.ToUpper(category[:1]) + category[1:]
	}
}

// SendNotification sends a notification for a specific event
func (n *Notifier) SendNotification(category, eventType string, message string, value *float64) error {
	if n.db == nil {
		return n.sendDirect(message)
	}

	// Get enabled rules for this event
	rules, err := n.db.GetEnabledRulesForEvent(category, eventType)
	if err != nil {
		return fmt.Errorf("failed to get notification rules: %w", err)
	}

	if len(rules) == 0 {
		return nil
	}

	var lastError error
	successCount := 0

	for _, rule := range rules {
		// Check threshold if applicable
		if value != nil && rule.ThresholdValue != nil {
			if !n.db.CheckThreshold(&rule, *value) {
				continue
			}
		}

		// Send notification
		if rule.Channel == nil {
			log.Warn().
				Int64("ruleID", rule.ID).
				Int64("channelID", rule.ChannelID).
				Msg("Rule has no channel associated, skipping")
			continue
		}

		if rule.Channel.URL != "" {
			var sendErr error

			if isNtfyURL(rule.Channel.URL) {
				sendErr = sendNtfy(rule.Channel.URL, notificationTitle(category), message)
			} else {
				tempNotifier, err := createSender(rule.Channel.URL)
				if err != nil {
					lastError = err
					errMsg := err.Error()
					if logErr := n.db.LogNotification(rule.ChannelID, rule.EventID, false, &errMsg, &message); logErr != nil {
						log.Error().Err(logErr).Msg("Failed to log notification error")
					}
					log.Error().
						Err(err).
						Int64("channelID", rule.ChannelID).
						Msg("Failed to create notifier for channel")
					continue
				}

				if tempNotifier == nil {
					lastError = fmt.Errorf("notifier is nil")
					errMsg := "notifier is nil"
					if logErr := n.db.LogNotification(rule.ChannelID, rule.EventID, false, &errMsg, &message); logErr != nil {
						log.Error().Err(logErr).Msg("Failed to log notification error")
					}
					continue
				}

				params := types.Params{types.TitleKey: notificationTitle(category)}
				errs := tempNotifier.Send(message, &params)
				for _, err := range errs {
					if err != nil {
						sendErr = err
						break
					}
				}
			}

			if sendErr != nil {
				lastError = sendErr
				errMsg := sendErr.Error()
				if logErr := n.db.LogNotification(rule.ChannelID, rule.EventID, false, &errMsg, &message); logErr != nil {
					log.Error().Err(logErr).Msg("Failed to log notification error")
				}
				log.Error().
					Err(sendErr).
					Int64("channelID", rule.ChannelID).
					Msg("Failed to send notification")
			} else {
				successCount++
				if logErr := n.db.LogNotification(rule.ChannelID, rule.EventID, true, nil, &message); logErr != nil {
					log.Error().Err(logErr).Msg("Failed to log notification success")
				}
			}
		}
	}

	if successCount == 0 && lastError != nil {
		return fmt.Errorf("failed to send any notifications: %w", lastError)
	}

	if successCount > 0 {
		log.Info().
			Int("sent", successCount).
			Int("total", len(rules)).
			Str("category", category).
			Str("eventType", eventType).
			Msg("Notifications sent")
	}

	return nil
}

// SendSpeedTestNotification sends a speed test notification
func (n *Notifier) SendSpeedTestNotification(result *SpeedTestResult) error {
	// Check for various conditions
	if result.Failed {
		var message strings.Builder
		fmt.Fprintf(&message, "[FAIL] Speed Test Failed - Provider: **%s** | Server: **%s**", result.Provider, result.ServerName)
		for i, failure := range result.Failures {
			if i > 0 && failure.ServerName != "" {
				fmt.Fprintf(&message, " | Retry Server: **%s**", failure.ServerName)
			}
			fmt.Fprintf(&message, " | Phase: **%s** | Reason: %s", failure.Phase, failure.Reason)
		}
		return n.SendNotification(database.NotificationCategorySpeedtest, database.NotificationEventSpeedtestFailed, message.String(), nil)
	}

	// Send test completion notification
	completeMessage := n.formatSpeedTestMessage(result)
	if err := n.SendNotification(database.NotificationCategorySpeedtest, database.NotificationEventSpeedtestComplete, completeMessage, nil); err != nil {
		log.Error().Err(err).Msg("Failed to send speed test complete notification")
	}

	// Check thresholds and send specific messages for violations
	if result.Ping > 0 {
		pingThreshold := n.getThresholdForEvent(database.NotificationCategorySpeedtest, database.NotificationEventSpeedtestPingHigh)
		pingMessage := n.formatHighPingMessage(result, pingThreshold)
		if err := n.SendNotification(database.NotificationCategorySpeedtest, database.NotificationEventSpeedtestPingHigh, pingMessage, &result.Ping); err != nil {
			log.Error().Err(err).Msg("Failed to send high ping notification")
		}
	}

	if result.Download > 0 {
		downloadMbps := result.Download
		downloadThreshold := n.getThresholdForEvent(database.NotificationCategorySpeedtest, database.NotificationEventSpeedtestDownloadLow)
		downloadMessage := n.formatLowDownloadMessage(result, downloadThreshold)
		if err := n.SendNotification(database.NotificationCategorySpeedtest, database.NotificationEventSpeedtestDownloadLow, downloadMessage, &downloadMbps); err != nil {
			log.Error().Err(err).Msg("Failed to send low download notification")
		}
	}

	if result.Upload > 0 {
		uploadMbps := result.Upload
		uploadThreshold := n.getThresholdForEvent(database.NotificationCategorySpeedtest, database.NotificationEventSpeedtestUploadLow)
		uploadMessage := n.formatLowUploadMessage(result, uploadThreshold)
		if err := n.SendNotification(database.NotificationCategorySpeedtest, database.NotificationEventSpeedtestUploadLow, uploadMessage, &uploadMbps); err != nil {
			log.Error().Err(err).Msg("Failed to send low upload notification")
		}
	}

	return nil
}

// SendPacketLossNotification sends a packet loss notification
func (n *Notifier) SendPacketLossNotification(monitorName string, host string, packetLoss float64, isDown bool, isRecovered bool) error {
	if isRecovered {
		message := fmt.Sprintf("[OK] Monitor Recovered - **%s** | Host: **%s** | Back Online", monitorName, host)
		return n.SendNotification(database.NotificationCategoryPacketLoss, database.NotificationEventPacketLossRecovered, message, nil)
	}

	if isDown {
		message := fmt.Sprintf("[DOWN] Monitor Down - **%s** | Host: **%s** | Unreachable (100%% packet loss)", monitorName, host)
		return n.SendNotification(database.NotificationCategoryPacketLoss, database.NotificationEventPacketLossDown, message, nil)
	}

	// High packet loss
	threshold := n.getThresholdForEvent(database.NotificationCategoryPacketLoss, database.NotificationEventPacketLossHigh)
	var message string
	if threshold != nil {
		message = fmt.Sprintf("[!] High Packet Loss - **%s** | Host: **%s** | Loss: **%.1f%%** (threshold: %.0f%%)", monitorName, host, packetLoss, *threshold)
	} else {
		message = fmt.Sprintf("[!] High Packet Loss - **%s** | Host: **%s** | Loss: **%.1f%%**", monitorName, host, packetLoss)
	}
	return n.SendNotification(database.NotificationCategoryPacketLoss, database.NotificationEventPacketLossHigh, message, &packetLoss)
}

// SendDNSNotification sends a DNS monitor down or recovered notification
func (n *Notifier) SendDNSNotification(monitorName string, host string, detail string, isDown bool) error {
	if isDown {
		message := fmt.Sprintf("[DOWN] DNS Monitor Down - **%s** | Resolver: **%s** | %s", monitorName, host, detail)
		return n.SendNotification(database.NotificationCategoryDNS, database.NotificationEventDNSDown, message, nil)
	}

	message := fmt.Sprintf("[OK] DNS Monitor Recovered - **%s** | Resolver: **%s** | %s", monitorName, host, detail)
	return n.SendNotification(database.NotificationCategoryDNS, database.NotificationEventDNSRecovered, message, nil)
}

// SendAgentNotification sends an agent-related notification
// For temperature notifications, agentName can include sensor info in format "agent|sensor"
func (n *Notifier) SendAgentNotification(agentName string, eventType string, value *float64) error {
	var message string

	// Parse agent name and optional sensor info
	parts := strings.Split(agentName, "|")
	actualAgentName := parts[0]
	sensorInfo := ""
	if len(parts) > 1 {
		sensorInfo = parts[1]
	}

	// Get threshold for the event type
	threshold := n.getThresholdForEvent(database.NotificationCategoryAgent, eventType)

	switch eventType {
	case database.NotificationEventAgentOffline:
		message = fmt.Sprintf("[OFFLINE] Agent Offline - **%s** | Connection lost", actualAgentName)
	case database.NotificationEventAgentOnline:
		message = fmt.Sprintf("[ONLINE] Agent Online - **%s** | Connection restored", actualAgentName)
	case database.NotificationEventAgentHighBandwidth:
		if value != nil {
			if threshold != nil {
				message = fmt.Sprintf("[!] High Bandwidth Usage - Agent: **%s** | Bandwidth: **%.1f Mbps** (threshold: %.0f Mbps)", actualAgentName, *value, *threshold)
			} else {
				message = fmt.Sprintf("[!] High Bandwidth Usage - Agent: **%s** | Bandwidth: **%.1f Mbps**", actualAgentName, *value)
			}
		} else {
			message = fmt.Sprintf("[!] High Bandwidth Usage - Agent: **%s** | Bandwidth: **Unknown**", actualAgentName)
		}
	case database.NotificationEventAgentLowDisk:
		if value != nil {
			if threshold != nil {
				message = fmt.Sprintf("[DISK] Low Disk Space - Agent: **%s** | Disk Usage: **%.1f%%** (threshold: %.0f%%)", actualAgentName, *value, *threshold)
			} else {
				message = fmt.Sprintf("[DISK] Low Disk Space - Agent: **%s** | Disk Usage: **%.1f%%**", actualAgentName, *value)
			}
		} else {
			message = fmt.Sprintf("[DISK] Low Disk Space - Agent: **%s** | Disk Usage: **Unknown**", actualAgentName)
		}
	case database.NotificationEventAgentHighCPU:
		if value != nil {
			if threshold != nil {
				message = fmt.Sprintf("[CPU] High CPU Usage - Agent: **%s** | CPU: **%.1f%%** (threshold: %.0f%%)", actualAgentName, *value, *threshold)
			} else {
				message = fmt.Sprintf("[CPU] High CPU Usage - Agent: **%s** | CPU: **%.1f%%**", actualAgentName, *value)
			}
		} else {
			message = fmt.Sprintf("[CPU] High CPU Usage - Agent: **%s** | CPU: **Unknown**", actualAgentName)
		}
	case database.NotificationEventAgentHighMemory:
		if value != nil {
			if threshold != nil {
				message = fmt.Sprintf("[MEM] High Memory Usage - Agent: **%s** | Memory: **%.1f%%** (threshold: %.0f%%)", actualAgentName, *value, *threshold)
			} else {
				message = fmt.Sprintf("[MEM] High Memory Usage - Agent: **%s** | Memory: **%.1f%%**", actualAgentName, *value)
			}
		} else {
			message = fmt.Sprintf("[MEM] High Memory Usage - Agent: **%s** | Memory: **Unknown**", actualAgentName)
		}
	case database.NotificationEventAgentHighTemp:
		if value != nil {
			if sensorInfo != "" {
				if threshold != nil {
					message = fmt.Sprintf("[TEMP] High Temperature - Agent: **%s** | **%s: %.1f°C** (threshold: %.0f°C)", actualAgentName, sensorInfo, *value, *threshold)
				} else {
					message = fmt.Sprintf("[TEMP] High Temperature - Agent: **%s** | **%s: %.1f°C**", actualAgentName, sensorInfo, *value)
				}
			} else {
				if threshold != nil {
					message = fmt.Sprintf("[TEMP] High Temperature - Agent: **%s** | Temperature: **%.1f°C** (threshold: %.0f°C)", actualAgentName, *value, *threshold)
				} else {
					message = fmt.Sprintf("[TEMP] High Temperature - Agent: **%s** | Temperature: **%.1f°C**", actualAgentName, *value)
				}
			}
		} else {
			message = fmt.Sprintf("[TEMP] High Temperature - Agent: **%s** | Temperature: **Unknown**", actualAgentName)
		}
	default:
		return fmt.Errorf("unknown agent event type: %s", eventType)
	}

	if message == "" {
		return fmt.Errorf("empty notification message for event type: %s", eventType)
	}

	return n.SendNotification(database.NotificationCategoryAgent, eventType, message, value)
}

// SendTestNotification sends a test notification
func (n *Notifier) SendTestNotification() error {
	return n.sendDirect("[TEST] Netronome Test - Your notifications are working correctly!")
}

// sendDirect sends a message to all configured endpoints (ntfy and shoutrrr router)
// without involving the database. Used by temporary notifiers and test notifications.
func (n *Notifier) sendDirect(message string) error {
	if n.router == nil && len(n.ntfyURLs) == 0 {
		return fmt.Errorf("no database or router configured")
	}

	var errs []error

	for _, ntfyURL := range n.ntfyURLs {
		if err := sendNtfy(ntfyURL, "Netronome", message); err != nil {
			errs = append(errs, err)
		}
	}

	if n.router != nil {
		params := types.Params{types.TitleKey: "Netronome"}
		for _, err := range n.router.Send(message, &params) {
			if err != nil {
				errs = append(errs, err)
			}
		}
	}

	if len(errs) > 0 {
		return errs[0]
	}

	return nil
}

// formatSpeedTestMessage formats a speed test result into a notification message
func (n *Notifier) formatSpeedTestMessage(result *SpeedTestResult) string {
	var sb strings.Builder

	if result.Failed {
		sb.WriteString("[FAIL] Speed Test Failed")
		if result.ServerName != "" {
			sb.WriteString(fmt.Sprintf(" - Server: **%s**", result.ServerName))
		}
		if result.Provider != "" {
			sb.WriteString(fmt.Sprintf(" | Provider: **%s**", result.Provider))
		}
		sb.WriteString("\nThe speed test failed to complete.")
		return sb.String()
	}

	sb.WriteString("[SPEEDTEST] Speed Test Results")
	if result.ServerName != "" {
		sb.WriteString(fmt.Sprintf(" - **%s**", result.ServerName))
	}
	if result.Provider != "" {
		sb.WriteString(fmt.Sprintf(" (%s)", result.Provider))
	}
	sb.WriteString("\n")

	// Results in compact format
	var metrics []string
	if result.Download > 0 {
		metrics = append(metrics, fmt.Sprintf("↓ **%.2f Mbps**", result.Download))
	}
	if result.Upload > 0 {
		metrics = append(metrics, fmt.Sprintf("↑ **%.2f Mbps**", result.Upload))
	}
	if result.Ping > 0 {
		metrics = append(metrics, fmt.Sprintf("Ping: **%.2f ms**", result.Ping))
	}
	if result.Jitter > 0 {
		metrics = append(metrics, fmt.Sprintf("Jitter: **%.2f ms**", result.Jitter))
	}

	if len(metrics) > 0 {
		sb.WriteString(strings.Join(metrics, " | "))
	}

	if result.ISP != "" {
		sb.WriteString(fmt.Sprintf("\nISP: **%s**", result.ISP))
	}

	return sb.String()
}

// formatLowDownloadMessage formats a notification message for download speed below threshold
func (n *Notifier) formatLowDownloadMessage(result *SpeedTestResult, threshold *float64) string {
	var sb strings.Builder
	sb.WriteString("[!] Low Download Speed Detected")

	if result.ServerName != "" {
		sb.WriteString(fmt.Sprintf(" - **%s**", result.ServerName))
	}
	if result.Provider != "" {
		sb.WriteString(fmt.Sprintf(" (%s)", result.Provider))
	}
	sb.WriteString("\n")

	// Show the low download speed prominently with threshold if available
	if threshold != nil {
		sb.WriteString(fmt.Sprintf("Download: **%.2f Mbps** (threshold: %.0f Mbps)", result.Download, *threshold))
	} else {
		sb.WriteString(fmt.Sprintf("Download: **%.2f Mbps**", result.Download))
	}

	// Add other metrics for context
	var otherMetrics []string
	if result.Upload > 0 {
		otherMetrics = append(otherMetrics, fmt.Sprintf("↑ %.2f Mbps", result.Upload))
	}
	if result.Ping > 0 {
		otherMetrics = append(otherMetrics, fmt.Sprintf("Ping: %.2f ms", result.Ping))
	}

	if len(otherMetrics) > 0 {
		sb.WriteString(" | ")
		sb.WriteString(strings.Join(otherMetrics, " | "))
	}

	return sb.String()
}

// formatLowUploadMessage formats a notification message for upload speed below threshold
func (n *Notifier) formatLowUploadMessage(result *SpeedTestResult, threshold *float64) string {
	var sb strings.Builder
	sb.WriteString("[!] Low Upload Speed Detected")

	if result.ServerName != "" {
		sb.WriteString(fmt.Sprintf(" - **%s**", result.ServerName))
	}
	if result.Provider != "" {
		sb.WriteString(fmt.Sprintf(" (%s)", result.Provider))
	}
	sb.WriteString("\n")

	// Show the low upload speed prominently with threshold if available
	if threshold != nil {
		sb.WriteString(fmt.Sprintf("Upload: **%.2f Mbps** (threshold: %.0f Mbps)", result.Upload, *threshold))
	} else {
		sb.WriteString(fmt.Sprintf("Upload: **%.2f Mbps**", result.Upload))
	}

	// Add other metrics for context
	var otherMetrics []string
	if result.Download > 0 {
		otherMetrics = append(otherMetrics, fmt.Sprintf("↓ %.2f Mbps", result.Download))
	}
	if result.Ping > 0 {
		otherMetrics = append(otherMetrics, fmt.Sprintf("Ping: %.2f ms", result.Ping))
	}

	if len(otherMetrics) > 0 {
		sb.WriteString(" | ")
		sb.WriteString(strings.Join(otherMetrics, " | "))
	}

	return sb.String()
}

// formatHighPingMessage formats a notification message for ping above threshold
func (n *Notifier) formatHighPingMessage(result *SpeedTestResult, threshold *float64) string {
	var sb strings.Builder
	sb.WriteString("[!] High Ping Detected")

	if result.ServerName != "" {
		sb.WriteString(fmt.Sprintf(" - **%s**", result.ServerName))
	}
	if result.Provider != "" {
		sb.WriteString(fmt.Sprintf(" (%s)", result.Provider))
	}
	sb.WriteString("\n")

	// Show the high ping prominently with threshold if available
	if threshold != nil {
		sb.WriteString(fmt.Sprintf("Ping: **%.2f ms** (threshold: %.0f ms)", result.Ping, *threshold))
	} else {
		sb.WriteString(fmt.Sprintf("Ping: **%.2f ms**", result.Ping))
	}

	// Add other metrics for context
	var otherMetrics []string
	if result.Download > 0 {
		otherMetrics = append(otherMetrics, fmt.Sprintf("↓ %.2f Mbps", result.Download))
	}
	if result.Upload > 0 {
		otherMetrics = append(otherMetrics, fmt.Sprintf("↑ %.2f Mbps", result.Upload))
	}
	if result.Jitter > 0 {
		otherMetrics = append(otherMetrics, fmt.Sprintf("Jitter: %.2f ms", result.Jitter))
	}

	if len(otherMetrics) > 0 {
		sb.WriteString(" | ")
		sb.WriteString(strings.Join(otherMetrics, " | "))
	}

	return sb.String()
}

// SpeedTestResult represents the result of a speed test
type SpeedTestResult struct {
	ServerName string
	Provider   string
	Download   float64
	Upload     float64
	Ping       float64
	Jitter     float64
	ISP        string
	Failed     bool

	Failures []SpeedTestFailure
}

// SpeedTestFailure explains why one attempt of a failed test did not produce a result.
type SpeedTestFailure struct {
	ServerName string
	Phase      string
	Reason     string
}
