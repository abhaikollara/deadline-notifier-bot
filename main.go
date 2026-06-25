package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	_ "modernc.org/sqlite"
)

// Notification intervals before deadline
var notifyBefore = []time.Duration{
	48 * time.Hour,
	24 * time.Hour,
	12 * time.Hour,
	6 * time.Hour,
	1 * time.Hour,
	30 * time.Minute,
	5 * time.Minute,
}

// JSON structures for loading deadlines.json
type Schedule struct {
	Courses []Course `json:"courses"`
}

type Course struct {
	Subject     string       `json:"subject"`
	Assignments []Assignment `json:"assignments"`
}

type Assignment struct {
	Name      string    `json:"name"`
	Timestamp time.Time `json:"timestamp"`
	Weight    string    `json:"weight"`
}

var db *sql.DB

func initDB() {
	var err error
	db, err = sql.Open("sqlite", "./deadlines.db")
	if err != nil {
		log.Fatal(err)
	}

	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS assignments (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			subject TEXT NOT NULL,
			name TEXT NOT NULL,
			deadline DATETIME NOT NULL,
			weight TEXT NOT NULL,
			UNIQUE(subject, name)
		);

		CREATE TABLE IF NOT EXISTS users (
			chat_id INTEGER PRIMARY KEY,
			joined_at DATETIME DEFAULT CURRENT_TIMESTAMP
		);

		CREATE TABLE IF NOT EXISTS completed (
			chat_id INTEGER NOT NULL,
			assignment_id INTEGER NOT NULL,
			completed_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (chat_id, assignment_id),
			FOREIGN KEY (assignment_id) REFERENCES assignments(id),
			FOREIGN KEY (chat_id) REFERENCES users(chat_id)
		);

		CREATE TABLE IF NOT EXISTS sent_notifications (
			chat_id INTEGER NOT NULL,
			assignment_id INTEGER NOT NULL,
			notify_label TEXT NOT NULL,
			sent_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (chat_id, assignment_id, notify_label),
			FOREIGN KEY (assignment_id) REFERENCES assignments(id),
			FOREIGN KEY (chat_id) REFERENCES users(chat_id)
		);
	`)
	if err != nil {
		log.Fatal(err)
	}
}

func loadDeadlinesIntoDB() {
	data, err := os.ReadFile("deadlines.json")
	if err != nil {
		log.Fatal("Error reading deadlines.json:", err)
	}

	var schedule Schedule
	if err := json.Unmarshal(data, &schedule); err != nil {
		log.Fatal("Error parsing deadlines.json:", err)
	}

	for _, course := range schedule.Courses {
		for _, a := range course.Assignments {
			_, err := db.Exec(
				`INSERT OR IGNORE INTO assignments (subject, name, deadline, weight) VALUES (?, ?, ?, ?)`,
				course.Subject, a.Name, a.Timestamp.UTC(), a.Weight,
			)
			if err != nil {
				log.Printf("Error inserting assignment: %v", err)
			}
		}
	}
	log.Println("✅ Deadlines loaded into database")
}

func registerUser(chatID int64) {
	_, _ = db.Exec(`INSERT OR IGNORE INTO users (chat_id) VALUES (?)`, chatID)
}

func markDone(chatID int64, assignmentID int) error {
	var exists bool
	err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM assignments WHERE id = ?)`, assignmentID).Scan(&exists)
	if err != nil || !exists {
		return fmt.Errorf("assignment not found")
	}

	_, err = db.Exec(`INSERT OR IGNORE INTO completed (chat_id, assignment_id) VALUES (?, ?)`, chatID, assignmentID)
	return err
}

func isCompleted(chatID int64, assignmentID int) bool {
	var exists bool
	db.QueryRow(`SELECT EXISTS(SELECT 1 FROM completed WHERE chat_id = ? AND assignment_id = ?)`, chatID, assignmentID).Scan(&exists)
	return exists
}

func wasNotificationSent(chatID int64, assignmentID int, label string) bool {
	var exists bool
	db.QueryRow(
		`SELECT EXISTS(SELECT 1 FROM sent_notifications WHERE chat_id = ? AND assignment_id = ? AND notify_label = ?)`,
		chatID, assignmentID, label,
	).Scan(&exists)
	return exists
}

func markNotificationSent(chatID int64, assignmentID int, label string) {
	_, _ = db.Exec(
		`INSERT OR IGNORE INTO sent_notifications (chat_id, assignment_id, notify_label) VALUES (?, ?, ?)`,
		chatID, assignmentID, label,
	)
}

type AssignmentRow struct {
	ID       int
	Subject  string
	Name     string
	Deadline time.Time
	Weight   string
}

func getUpcomingAssignments(days int) ([]AssignmentRow, error) {
	now := time.Now().UTC()
	until := now.Add(time.Duration(days) * 24 * time.Hour)

	rows, err := db.Query(
		`SELECT id, subject, name, deadline, weight FROM assignments WHERE deadline > ? AND deadline <= ? ORDER BY deadline ASC`,
		now, until,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []AssignmentRow
	for rows.Next() {
		var a AssignmentRow
		if err := rows.Scan(&a.ID, &a.Subject, &a.Name, &a.Deadline, &a.Weight); err != nil {
			continue
		}
		results = append(results, a)
	}
	return results, nil
}

func getAllPendingAssignments(chatID int64) ([]AssignmentRow, error) {
	now := time.Now().UTC()
	rows, err := db.Query(
		`SELECT a.id, a.subject, a.name, a.deadline, a.weight
		 FROM assignments a
		 WHERE a.deadline > ?
		   AND NOT EXISTS (SELECT 1 FROM completed c WHERE c.chat_id = ? AND c.assignment_id = a.id)
		 ORDER BY a.deadline ASC`,
		now, chatID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []AssignmentRow
	for rows.Next() {
		var a AssignmentRow
		if err := rows.Scan(&a.ID, &a.Subject, &a.Name, &a.Deadline, &a.Weight); err != nil {
			continue
		}
		results = append(results, a)
	}
	return results, nil
}

func formatDuration(d time.Duration) string {
	if d < 0 {
		d = -d
	}
	days := int(d.Hours()) / 24
	hours := int(d.Hours()) % 24
	mins := int(d.Minutes()) % 60

	parts := []string{}
	if days > 0 {
		parts = append(parts, fmt.Sprintf("%dd", days))
	}
	if hours > 0 {
		parts = append(parts, fmt.Sprintf("%dh", hours))
	}
	if mins > 0 {
		parts = append(parts, fmt.Sprintf("%dm", mins))
	}
	if len(parts) == 0 {
		return "now"
	}
	return strings.Join(parts, " ")
}

func sendAssignmentCard(bot *tgbotapi.BotAPI, chatID int64, a AssignmentRow) {
	ist := time.FixedZone("IST", 5*3600+30*60)
	deadlineStr := a.Deadline.In(ist).Format("Mon, 02 Jan 3:04 PM")

	if isCompleted(chatID, a.ID) {
		text := fmt.Sprintf(
			"✅ *%s \\- %s*",
			escapeMarkdown(a.Subject),
			escapeMarkdown(a.Name),
		)
		msg := tgbotapi.NewMessage(chatID, text)
		msg.ParseMode = "MarkdownV2"
		msg.ReplyMarkup = tgbotapi.NewInlineKeyboardMarkup(
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("↩️ Mark as Pending", fmt.Sprintf("undo:%d", a.ID)),
			),
		)
		bot.Send(msg)
		return
	}

	timeLeft := time.Until(a.Deadline)

	status := "⏳"
	if timeLeft < 24*time.Hour {
		status = "🔴"
	} else if timeLeft < 3*24*time.Hour {
		status = "🟡"
	}

	text := fmt.Sprintf(
		"%s *%s \\- %s*\n\n📅 Due: %s\n⏳ Time left: %s",
		status,
		escapeMarkdown(a.Subject),
		escapeMarkdown(a.Name),
		escapeMarkdown(deadlineStr),
		escapeMarkdown(formatDuration(timeLeft)),
	)

	msg := tgbotapi.NewMessage(chatID, text)
	msg.ParseMode = "MarkdownV2"
	msg.ReplyMarkup = tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("✅ Mark as Done", fmt.Sprintf("done:%d", a.ID)),
		),
	)
	bot.Send(msg)
}

func escapeMarkdown(s string) string {
	replacer := strings.NewReplacer(
		"_", "\\_",
		"*", "\\*",
		"[", "\\[",
		"]", "\\]",
		"(", "\\(",
		")", "\\)",
		"~", "\\~",
		"`", "\\`",
		">", "\\>",
		"#", "\\#",
		"+", "\\+",
		"-", "\\-",
		"=", "\\=",
		"|", "\\|",
		"{", "\\{",
		"}", "\\}",
		".", "\\.",
		"!", "\\!",
	)
	return replacer.Replace(s)
}

func handleStart(bot *tgbotapi.BotAPI, chatID int64) {
	registerUser(chatID)

	text := "👋 *Welcome to Deadline Notifier Bot\\!*\n\n" +
		"I'll remind you about your upcoming assignment deadlines so you never miss one\\! 📝\n\n" +
		"📅 *Assignments due in the next 5 days:*"

	msg := tgbotapi.NewMessage(chatID, text)
	msg.ParseMode = "MarkdownV2"
	bot.Send(msg)

	assignments, err := getUpcomingAssignments(5)
	if err != nil {
		log.Printf("Error fetching assignments: %v", err)
		return
	}

	if len(assignments) == 0 {
		m := tgbotapi.NewMessage(chatID, "🎉 No upcoming assignments in the next 5 days\\! Enjoy your free time\\!")
		m.ParseMode = "MarkdownV2"
		bot.Send(m)
		return
	}

	for _, a := range assignments {
		sendAssignmentCard(bot, chatID, a)
	}
}

func handleUpcoming(bot *tgbotapi.BotAPI, chatID int64) {
	registerUser(chatID)

	assignments, err := getUpcomingAssignments(5)
	if err != nil {
		log.Printf("Error fetching assignments: %v", err)
		return
	}

	if len(assignments) == 0 {
		m := tgbotapi.NewMessage(chatID, "🎉 No assignments due in the next 5 days\\!")
		m.ParseMode = "MarkdownV2"
		bot.Send(m)
		return
	}

	header := tgbotapi.NewMessage(chatID, fmt.Sprintf("📅 *Assignments due in the next 5 days \\(%d\\):*", len(assignments)))
	header.ParseMode = "MarkdownV2"
	bot.Send(header)

	for _, a := range assignments {
		sendAssignmentCard(bot, chatID, a)
	}
}

func getAllAssignments(chatID int64) ([]AssignmentRow, error) {
	rows, err := db.Query(
		`SELECT a.id, a.subject, a.name, a.deadline, a.weight
		 FROM assignments a
		 ORDER BY a.deadline ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []AssignmentRow
	for rows.Next() {
		var a AssignmentRow
		if err := rows.Scan(&a.ID, &a.Subject, &a.Name, &a.Deadline, &a.Weight); err != nil {
			continue
		}
		results = append(results, a)
	}
	return results, nil
}

func handleAll(bot *tgbotapi.BotAPI, chatID int64) {
	registerUser(chatID)

	assignments, err := getAllAssignments(chatID)
	if err != nil {
		log.Printf("Error fetching assignments: %v", err)
		return
	}

	if len(assignments) == 0 {
		m := tgbotapi.NewMessage(chatID, "📭 No assignments found\\!")
		m.ParseMode = "MarkdownV2"
		bot.Send(m)
		return
	}

	ist := time.FixedZone("IST", 5*3600+30*60)
	now := time.Now()
	var sb strings.Builder
	sb.WriteString("📋 *All Assignments:*\n")
	currentSubject := ""

	for _, a := range assignments {
		if a.Subject != currentSubject {
			currentSubject = a.Subject
			sb.WriteString(fmt.Sprintf("\n📚 *%s*\n\n", escapeMarkdown(a.Subject)))
		}

		done := isCompleted(chatID, a.ID)
		missed := a.Deadline.Before(now) && !done

		status := "⏳"
		if done {
			status = "✅"
		} else if missed {
			status = "❌"
		} else if time.Until(a.Deadline) < 24*time.Hour {
			status = "🔴"
		} else if time.Until(a.Deadline) < 3*24*time.Hour {
			status = "🟡"
		}

		deadlineStr := a.Deadline.In(ist).Format("02 Jan, 3:04 PM")
		sb.WriteString(fmt.Sprintf("  %s *%s*\n       %s\n", status, escapeMarkdown(a.Name), escapeMarkdown(deadlineStr)))
	}

	msg := tgbotapi.NewMessage(chatID, sb.String())
	msg.ParseMode = "MarkdownV2"
	bot.Send(msg)
}

func handleReset(bot *tgbotapi.BotAPI, chatID int64) {
	msg := tgbotapi.NewMessage(chatID, "⚠️ *Are you sure\\?*\n\nThis will clear all your completion data and notification history\\. You cannot undo this\\.")
	msg.ParseMode = "MarkdownV2"
	msg.ReplyMarkup = tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("🗑 Yes, reset everything", "reset:confirm"),
			tgbotapi.NewInlineKeyboardButtonData("❌ Cancel", "reset:cancel"),
		),
	)
	bot.Send(msg)
}

func resetUserData(chatID int64) {
	db.Exec(`DELETE FROM completed WHERE chat_id = ?`, chatID)
	db.Exec(`DELETE FROM sent_notifications WHERE chat_id = ?`, chatID)
}

func handleCallbackQuery(bot *tgbotapi.BotAPI, callback *tgbotapi.CallbackQuery) {
	chatID := callback.Message.Chat.ID
	data := callback.Data

	switch data {
	case "cmd:upcoming":
		bot.Request(tgbotapi.NewCallback(callback.ID, ""))
		handleUpcoming(bot, chatID)
		return
	case "cmd:all":
		bot.Request(tgbotapi.NewCallback(callback.ID, ""))
		handleAll(bot, chatID)
		return
	case "cmd:summary":
		bot.Request(tgbotapi.NewCallback(callback.ID, ""))
		handleSummary(bot, chatID)
		return
	case "cmd:help":
		bot.Request(tgbotapi.NewCallback(callback.ID, ""))
		handleHelp(bot, chatID)
		return
	case "cmd:reset":
		bot.Request(tgbotapi.NewCallback(callback.ID, ""))
		handleReset(bot, chatID)
		return
	case "reset:confirm":
		resetUserData(chatID)
		bot.Request(tgbotapi.NewCallback(callback.ID, "🗑 Data cleared!"))
		edit := tgbotapi.NewEditMessageText(chatID, callback.Message.MessageID, "🗑 *All data has been reset\\!*\n\nYour completions and notification history have been cleared\\. You'll start receiving reminders again for all assignments\\.")
		edit.ParseMode = "MarkdownV2"
		bot.Send(edit)
		return
	case "reset:cancel":
		bot.Request(tgbotapi.NewCallback(callback.ID, ""))
		edit := tgbotapi.NewEditMessageText(chatID, callback.Message.MessageID, "👍 Reset cancelled\\. Your data is safe\\!")
		edit.ParseMode = "MarkdownV2"
		bot.Send(edit)
		return
	}

	if strings.HasPrefix(data, "undo:") {
		id, err := strconv.Atoi(strings.TrimPrefix(data, "undo:"))
		if err != nil {
			return
		}

		if !isCompleted(chatID, id) {
			bot.Request(tgbotapi.NewCallback(callback.ID, "ℹ️ Already pending!"))
			return
		}

		db.Exec(`DELETE FROM completed WHERE chat_id = ? AND assignment_id = ?`, chatID, id)
		bot.Request(tgbotapi.NewCallback(callback.ID, "↩️ Marked as pending!"))

		var a AssignmentRow
		db.QueryRow(`SELECT id, subject, name, deadline, weight FROM assignments WHERE id = ?`, id).Scan(&a.ID, &a.Subject, &a.Name, &a.Deadline, &a.Weight)

		ist := time.FixedZone("IST", 5*3600+30*60)
		timeLeft := time.Until(a.Deadline)
		status := "⏳"
		if timeLeft < 24*time.Hour {
			status = "🔴"
		} else if timeLeft < 3*24*time.Hour {
			status = "🟡"
		}
		deadlineStr := a.Deadline.In(ist).Format("Mon, 02 Jan 3:04 PM")

		newText := fmt.Sprintf(
			"%s *%s \\- %s*\n\n📅 Due: %s\n⏳ Time left: %s",
			status,
			escapeMarkdown(a.Subject),
			escapeMarkdown(a.Name),
			escapeMarkdown(deadlineStr),
			escapeMarkdown(formatDuration(timeLeft)),
		)
		edit := tgbotapi.NewEditMessageText(chatID, callback.Message.MessageID, newText)
		edit.ParseMode = "MarkdownV2"
		markup := tgbotapi.NewInlineKeyboardMarkup(
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("✅ Mark as Done", fmt.Sprintf("done:%d", id)),
			),
		)
		edit.ReplyMarkup = &markup
		bot.Send(edit)
		return
	}

	if !strings.HasPrefix(data, "done:") {
		return
	}

	id, err := strconv.Atoi(strings.TrimPrefix(data, "done:"))
	if err != nil {
		return
	}

	if isCompleted(chatID, id) {
		cb := tgbotapi.NewCallback(callback.ID, "ℹ️ Already marked as done!")
		bot.Request(cb)
		return
	}

	if err := markDone(chatID, id); err != nil {
		cb := tgbotapi.NewCallback(callback.ID, "❌ Assignment not found")
		bot.Request(cb)
		return
	}

	// Acknowledge the callback
	cb := tgbotapi.NewCallback(callback.ID, "✅ Marked as done!")
	bot.Request(cb)

	// Update the original message to show it's completed
	var name, subject string
	db.QueryRow(`SELECT subject, name FROM assignments WHERE id = ?`, id).Scan(&subject, &name)

	newText := fmt.Sprintf("✅ *%s \\- %s*\n\nGreat job\\! 🎉",
		escapeMarkdown(subject), escapeMarkdown(name))

	edit := tgbotapi.NewEditMessageText(chatID, callback.Message.MessageID, newText)
	edit.ParseMode = "MarkdownV2"
	markup := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("↩️ Mark as Pending", fmt.Sprintf("undo:%d", id)),
		),
	)
	edit.ReplyMarkup = &markup
	bot.Send(edit)
}

func handleSummary(bot *tgbotapi.BotAPI, chatID int64) {
	registerUser(chatID)
	now := time.Now().UTC()

	var total, done, pending, missed int

	db.QueryRow(`SELECT COUNT(*) FROM assignments`).Scan(&total)
	db.QueryRow(`SELECT COUNT(*) FROM assignments a WHERE EXISTS (SELECT 1 FROM completed c WHERE c.chat_id = ? AND c.assignment_id = a.id)`, chatID).Scan(&done)
	db.QueryRow(`SELECT COUNT(*) FROM assignments a WHERE a.deadline > ? AND NOT EXISTS (SELECT 1 FROM completed c WHERE c.chat_id = ? AND c.assignment_id = a.id)`, now, chatID).Scan(&pending)
	db.QueryRow(`SELECT COUNT(*) FROM assignments a WHERE a.deadline <= ? AND NOT EXISTS (SELECT 1 FROM completed c WHERE c.chat_id = ? AND c.assignment_id = a.id)`, now, chatID).Scan(&missed)

	text := fmt.Sprintf(
		"📊 *Assignment Summary*\n\n"+
			"📋 Total: %d\n"+
			"✅ Completed: %d\n"+
			"⏳ Pending: %d\n"+
			"❌ Missed: %d\n\n"+
			"📈 Progress: %d%%",
		total, done, pending, missed,
		func() int {
			if total == 0 {
				return 0
			}
			return done * 100 / total
		}(),
	)

	msg := tgbotapi.NewMessage(chatID, text)
	msg.ParseMode = "MarkdownV2"
	bot.Send(msg)
}

func handleHelp(bot *tgbotapi.BotAPI, chatID int64) {
	text := "🤖 *Deadline Notifier Bot*\n\n" +
		"I send you reminders before your assignment deadlines\\:\n" +
		"  ⏰ 2 days, 1 day, 12h, 6h, 1h, 30min, 5min before\n" +
		"  🔔 And once after the deadline passes\n\n" +
		"*Commands:*\n" +
		"  /start \\- Welcome message \\+ next 5 days\n" +
		"  /upcoming \\- Assignments due in next 5 days\n" +
		"  /all \\- All assignments in one message\n" +
		"  /summary \\- Assignment summary\n" +
		"  /reset \\- Clear all your data\n" +
		"  /help \\- This message"

	msg := tgbotapi.NewMessage(chatID, text)
	msg.ParseMode = "MarkdownV2"
	bot.Send(msg)
}

func notifyLabel(d time.Duration) string {
	switch d {
	case 48 * time.Hour:
		return "2d"
	case 24 * time.Hour:
		return "1d"
	case 12 * time.Hour:
		return "12h"
	case 6 * time.Hour:
		return "6h"
	case 1 * time.Hour:
		return "1h"
	case 30 * time.Minute:
		return "30m"
	case 5 * time.Minute:
		return "5m"
	default:
		return fmt.Sprintf("%v", d)
	}
}

func notifyEmoji(d time.Duration) string {
	switch {
	case d >= 24*time.Hour:
		return "📅"
	case d >= 6*time.Hour:
		return "⏰"
	case d >= 1*time.Hour:
		return "⚠️"
	case d >= 30*time.Minute:
		return "🚨"
	default:
		return "🔥"
	}
}

func notifyText(d time.Duration) string {
	switch d {
	case 48 * time.Hour:
		return "2 days"
	case 24 * time.Hour:
		return "1 day"
	case 12 * time.Hour:
		return "12 hours"
	case 6 * time.Hour:
		return "6 hours"
	case 1 * time.Hour:
		return "1 hour"
	case 30 * time.Minute:
		return "30 minutes"
	case 5 * time.Minute:
		return "5 minutes"
	default:
		return formatDuration(d)
	}
}

func runNotifier(bot *tgbotapi.BotAPI) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	ist := time.FixedZone("IST", 5*3600+30*60)

	for range ticker.C {
		now := time.Now().UTC()

		// Get all users
		userRows, err := db.Query(`SELECT chat_id FROM users`)
		if err != nil {
			log.Printf("Error fetching users: %v", err)
			continue
		}

		var chatIDs []int64
		for userRows.Next() {
			var chatID int64
			userRows.Scan(&chatID)
			chatIDs = append(chatIDs, chatID)
		}
		userRows.Close()

		// Get all assignments (including recently passed ones for the "overdue" notification)
		assignmentRows, err := db.Query(
			`SELECT id, subject, name, deadline, weight FROM assignments WHERE deadline > ?`,
			now.Add(-1*time.Hour),
		)
		if err != nil {
			log.Printf("Error fetching assignments: %v", err)
			continue
		}

		var assignments []AssignmentRow
		for assignmentRows.Next() {
			var a AssignmentRow
			assignmentRows.Scan(&a.ID, &a.Subject, &a.Name, &a.Deadline, &a.Weight)
			assignments = append(assignments, a)
		}
		assignmentRows.Close()

		for _, chatID := range chatIDs {
			for _, a := range assignments {
				if isCompleted(chatID, a.ID) {
					continue
				}

				timeUntil := a.Deadline.Sub(now)

				// Check if deadline has passed (send overdue notification)
				if timeUntil <= 0 {
					label := "overdue"
					if !wasNotificationSent(chatID, a.ID, label) {
						deadlineStr := a.Deadline.In(ist).Format("Mon, 02 Jan 3:04 PM")
						text := fmt.Sprintf(
							"🚫 *DEADLINE PASSED*\n\n*%s \\- %s*\n\n📅 Was due: %s\n\nThe deadline has passed\\! If you've submitted, mark it as done\\.",
							escapeMarkdown(a.Subject),
							escapeMarkdown(a.Name),
							escapeMarkdown(deadlineStr),
						)
						msg := tgbotapi.NewMessage(chatID, text)
						msg.ParseMode = "MarkdownV2"
						msg.ReplyMarkup = tgbotapi.NewInlineKeyboardMarkup(
							tgbotapi.NewInlineKeyboardRow(
								tgbotapi.NewInlineKeyboardButtonData("✅ Mark as Done", fmt.Sprintf("done:%d", a.ID)),
							),
						)
						if _, err := bot.Send(msg); err == nil {
							markNotificationSent(chatID, a.ID, label)
						}
					}
					continue
				}

				// Check each notification interval
				for _, interval := range notifyBefore {
					if timeUntil <= interval {
						label := notifyLabel(interval)
						if !wasNotificationSent(chatID, a.ID, label) {
							deadlineStr := a.Deadline.In(ist).Format("Mon, 02 Jan 3:04 PM")
							emoji := notifyEmoji(interval)
							text := fmt.Sprintf(
								"%s *REMINDER: %s left\\!*\n\n*%s \\- %s*\n\n📅 Due: %s",
								emoji,
								escapeMarkdown(notifyText(interval)),
								escapeMarkdown(a.Subject),
								escapeMarkdown(a.Name),
								escapeMarkdown(deadlineStr),
							)
							msg := tgbotapi.NewMessage(chatID, text)
							msg.ParseMode = "MarkdownV2"
							msg.ReplyMarkup = tgbotapi.NewInlineKeyboardMarkup(
								tgbotapi.NewInlineKeyboardRow(
									tgbotapi.NewInlineKeyboardButtonData("✅ Mark as Done", fmt.Sprintf("done:%d", a.ID)),
								),
							)
							if _, err := bot.Send(msg); err == nil {
								markNotificationSent(chatID, a.ID, label)
							}
						}
					}
				}
			}
		}
	}
}

type Config struct {
	TelegramBotToken string `json:"telegram_bot_token"`
}

func loadConfig() Config {
	data, err := os.ReadFile("config.json")
	if err != nil {
		log.Fatal("❌ Error reading config.json:", err)
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		log.Fatal("❌ Error parsing config.json:", err)
	}
	if cfg.TelegramBotToken == "" {
		log.Fatal("❌ telegram_bot_token is empty in config.json")
	}
	return cfg
}

func main() {
	cfg := loadConfig()

	initDB()
	defer db.Close()

	loadDeadlinesIntoDB()

	bot, err := tgbotapi.NewBotAPI(cfg.TelegramBotToken)
	if err != nil {
		log.Fatal("❌ Failed to create bot:", err)
	}

	log.Printf("🤖 Bot started as @%s", bot.Self.UserName)

	// Start the notification scheduler in background
	go runNotifier(bot)

	// Listen for messages
	u := tgbotapi.NewUpdate(0)
	u.Timeout = 60

	updates := bot.GetUpdatesChan(u)

	for update := range updates {
		if update.CallbackQuery != nil {
			handleCallbackQuery(bot, update.CallbackQuery)
			continue
		}

		if update.Message == nil {
			continue
		}

		chatID := update.Message.Chat.ID
		text := update.Message.Text

		switch {
		case text == "/start" || text == fmt.Sprintf("/start@%s", bot.Self.UserName):
			handleStart(bot, chatID)
		case text == "/upcoming" || text == fmt.Sprintf("/upcoming@%s", bot.Self.UserName):
			handleUpcoming(bot, chatID)
		case text == "/all" || text == fmt.Sprintf("/all@%s", bot.Self.UserName):
			handleAll(bot, chatID)
		case text == "/summary" || text == fmt.Sprintf("/summary@%s", bot.Self.UserName):
			handleSummary(bot, chatID)
		case text == "/reset" || text == fmt.Sprintf("/reset@%s", bot.Self.UserName):
			handleReset(bot, chatID)
		case text == "/help" || text == fmt.Sprintf("/help@%s", bot.Self.UserName):
			handleHelp(bot, chatID)
		default:
			m := tgbotapi.NewMessage(chatID, "🤖 Please use one of the commands below:")
			m.ReplyMarkup = tgbotapi.NewInlineKeyboardMarkup(
				tgbotapi.NewInlineKeyboardRow(
					tgbotapi.NewInlineKeyboardButtonData("📅 Upcoming", "cmd:upcoming"),
					tgbotapi.NewInlineKeyboardButtonData("📋 All", "cmd:all"),
				),
				tgbotapi.NewInlineKeyboardRow(
					tgbotapi.NewInlineKeyboardButtonData("📊 Summary", "cmd:summary"),
					tgbotapi.NewInlineKeyboardButtonData("🗑 Reset", "cmd:reset"),
				),
				tgbotapi.NewInlineKeyboardRow(
					tgbotapi.NewInlineKeyboardButtonData("❓ Help", "cmd:help"),
				),
			)
			bot.Send(m)
		}
	}
}
