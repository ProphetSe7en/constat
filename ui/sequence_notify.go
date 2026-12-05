package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
)

// seqRunMessage is the text of a run notification, shared by Discord and
// Gotify.
type seqRunMessage struct {
	Title string   // "Sequence failed: Media"
	Lines []string // plain sentences, one per line
}

// buildSeqRunMessage describes a finished run in plain words.
func buildSeqRunMessage(seq Sequence, rec SeqRunRecord) seqRunMessage {
	verb := "done"
	if rec.Result == "failed" {
		verb = "failed"
	}
	m := seqRunMessage{Title: fmt.Sprintf("Sequence %s: %s", verb, seq.Name)}

	action := map[string]string{"start": "Start", "stop": "Stop", "restart": "Restart"}[rec.Mode]
	if action == "" {
		action = rec.Mode
	}
	by := "started by hand"
	if rec.Trigger != "" && rec.Trigger != "manual" {
		by = "started automatically, " + strings.TrimPrefix(rec.Trigger, "auto: ")
	}
	first := fmt.Sprintf("%s, %s, took %s.", action, by, fmtSeconds(rec.Duration))
	if rec.Cascade {
		first = fmt.Sprintf("%s of the stages after the critical container, %s, took %s.", action, by, fmtSeconds(rec.Duration))
	}
	m.Lines = append(m.Lines, first)
	if rec.Attempts > 1 {
		m.Lines = append(m.Lines, fmt.Sprintf("Tried %d times.", rec.Attempts))
	}

	var failed, kept []string
	for _, it := range append(append([]RunItem(nil), rec.StopItems...), rec.Items...) {
		switch it.Status {
		case "failed":
			line := it.Container
			if it.Log != "" {
				line += " (" + it.Log + ")"
			}
			failed = append(failed, line)
		case "kept":
			kept = append(kept, it.Container)
		}
	}
	if len(failed) > 0 {
		m.Lines = append(m.Lines, "Failed: "+strings.Join(failed, ", ")+".")
	} else if rec.Error != "" {
		m.Lines = append(m.Lines, "Error: "+rec.Error+".")
	}
	if len(kept) > 0 {
		m.Lines = append(m.Lines, "Left running, another sequence uses it: "+strings.Join(kept, ", ")+".")
	}
	if rec.ChainStopped {
		m.Lines = append(m.Lines, "The rest of the chain was not started.")
	}
	return m
}

func fmtSeconds(sec float64) string {
	if sec < 60 {
		return fmt.Sprintf("%.1f s", sec)
	}
	d := time.Duration(sec * float64(time.Second)).Round(time.Second)
	return fmt.Sprintf("%d min %d s", int(d.Minutes()), int(d.Seconds())%60)
}

// notifySequenceRun sends a finished run to Discord (the health webhook, or
// the state webhook when there is none) and to Gotify, honouring the same
// on/off switches as every other constat message.
func notifySequenceRun(seq Sequence, rec SeqRunRecord) {
	cfg, err := ReadConfig(configPath)
	if err != nil || cfg == nil {
		return
	}
	botName := cfg.BotName
	if botName == "" {
		botName = "Constat"
	}
	m := buildSeqRunMessage(seq, rec)
	failed := rec.Result == "failed"

	webhook := cfg.WebhookHealth
	if webhook == "" {
		webhook = cfg.WebhookState
	}
	if cfg.EnableDiscord == "true" && webhook != "" {
		colorHex, fallback, icon := cfg.ColorStarted, int64(0x57f287), "▶"
		if failed {
			colorHex, fallback, icon = cfg.ColorDied, 0xed4245, "✗"
		}
		color, perr := strconv.ParseInt(strings.TrimPrefix(colorHex, "#"), 16, 32)
		if perr != nil || colorHex == "" {
			color = fallback
		}
		desc := strings.Join(m.Lines, "\n")
		if cfg.ServerLabel != "" {
			desc += "\n(" + cfg.ServerLabel + ")"
		}
		payload := map[string]any{
			"username": botName,
			"embeds": []map[string]any{{
				"author":      map[string]string{"name": fmt.Sprintf("%s %s: %s", icon, botName, m.Title)},
				"description": desc,
				"color":       color,
				"footer":      map[string]string{"text": fmt.Sprintf("Constat v%s by ProphetSe7en", Version)},
				"timestamp":   time.Now().UTC().Format(time.RFC3339),
			}},
		}
		body, _ := json.Marshal(payload)
		resp, err := sharedNotifyClient.Post(webhook, "application/json", bytes.NewReader(body))
		if err != nil {
			log.Printf("Discord sequence notice: send failed: %v", err)
		} else {
			resp.Body.Close()
		}
	}

	priority := 3
	if failed {
		priority = 5
	}
	sendGotifyMessage(fmt.Sprintf("%s: %s", botName, m.Title), strings.Join(m.Lines, "\n\n"), priority)
}
