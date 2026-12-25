package platform

import (
	"context"
	"fmt"
	"time"

	"github.com/kasidit-wansudon/nexusops/internal/monitor/alert"
	"github.com/kasidit-wansudon/nexusops/internal/notification"
	"github.com/kasidit-wansudon/nexusops/internal/pipeline/runner"
	"github.com/kasidit-wansudon/nexusops/internal/team/activity"
)

// setUpNotifications connects the channels named in the settings.
func (s *Service) setUpNotifications() {
	s.notifier.OnError = func(err error) { s.logf("%v", err) }
	s.alerts.OnError = func(channel string, err error) {
		s.logf("alert to %s: %v", channel, notification.WithoutAddress(err))
	}
	if u := s.cfg.SlackWebhookURL; u != "" {
		s.notifier.RegisterChannel("slack", notification.NewSlackNotifier(u, "", "NexusOps", ""))
		s.alerts.AddChannel("slack", &alert.SlackChannel{WebhookURL: u})
		s.channels = append(s.channels, "slack")
	}
	if u := s.cfg.DiscordWebhookURL; u != "" {
		s.notifier.RegisterChannel("discord", notification.NewDiscordNotifier(u))
		s.alerts.AddChannel("discord", &alert.DiscordChannel{WebhookURL: u})
		s.channels = append(s.channels, "discord")
	}
	if u := s.cfg.NotifyWebhookURL; u != "" {
		s.notifier.RegisterChannel("webhook", notification.NewWebhookNotifier(u, s.cfg.NotifySecret, nil))
		s.alerts.AddChannel("webhook", &alert.WebhookChannel{URL: u, Secret: s.cfg.NotifySecret})
		s.channels = append(s.channels, "webhook")
	}
	s.alerts.AddRule(&alert.Rule{
		ID: "docker", Name: "Docker does not answer", Condition: "docker_down", Duration: alertAfter,
		Severity: alert.SeverityCritical, Enabled: true, Channels: s.channels,
	})
}

func (s *Service) send(n *notification.Notification) {
	if len(s.channels) == 0 {
		return
	}
	n.Channels = s.channels
	go s.notifier.SendAsync(n)
}

func (s *Service) notifyDeployment(d *Deployment) {
	version := fmt.Sprintf("v%d", d.Version)
	if d.Error != "" {
		s.notifyDeployFailure(d.ProjectID, d.Environment, version, d.Error)
	} else if s.state.Notify.DeploySuccess {
		s.send(notification.BuildDeployNotification(d.ProjectID, d.Environment, "succeeded", version))
	}
}

func (s *Service) notifyDeployFailure(project, environment, version, problem string) {
	if s.state.Notify.DeployFailure {
		n := notification.BuildDeployNotification(project, environment, "failed", version)
		n.Metadata["error"] = firstLine(problem)
		s.send(n)
	}
}

func (s *Service) notifyRun(r *Run) {
	number := fmt.Sprintf("#%d", r.Number)
	if r.Status == runner.StatusFailed && s.state.Notify.PipelineFailure {
		n := notification.BuildPipelineNotification(r.ProjectID, number, "failed")
		n.Metadata["error"] = firstLine(r.Error)
		s.send(n)
	}
	if r.Status == runner.StatusSuccess && s.state.Notify.PipelineSuccess {
		s.send(notification.BuildPipelineNotification(r.ProjectID, number, "succeeded"))
	}
}

// NotifyStatus is what the settings page shows.
type NotifyStatus struct {
	NotifySettings
	Channels []string `json:"channels"`
}

// Notifications returns the settings and the configured channels.
func (s *Service) Notifications() NotifyStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return NotifyStatus{NotifySettings: s.state.Notify, Channels: append([]string{}, s.channels...)}
}

// SetNotifications changes which events are sent.
func (s *Service) SetNotifications(a Actor, n NotifySettings) (NotifyStatus, error) {
	s.mu.Lock()
	s.state.Notify = n
	s.record(activity.EventSettingsChanged, a.UserID, "", "changed the notification settings")
	s.save()
	err := s.saveErr
	s.mu.Unlock()
	return s.Notifications(), err
}

// TestNotification sends a message to all channels and waits for the result.
func (s *Service) TestNotification(ctx context.Context) error {
	if len(s.channels) == 0 {
		return invalid("no notification channel is configured")
	}
	return s.notifier.Send(ctx, &notification.Notification{
		Type: "test", Title: "NexusOps test message", Message: "Notifications work.",
		Channels: s.channels, CreatedAt: time.Now(),
	})
}
