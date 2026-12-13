package manual

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	reasonr "github.com/tycheg/reasonr-compiler"
)

// training reports a trainee's lessons to the product's Training module
// (reasonr-training, plan 0045 of reasonr-compiler, T1): the trainee joins
// at the first lesson, the model's courses are published, and each lesson's
// verdict is an attempt, recorded as the role trainer.
type training struct {
	url     string
	auth    string // the Authorization header: "Test role=trainer" on a test engine
	trainee string // the trainee's id: the product's person
	name    string
	team    string
	client  *http.Client

	mu     sync.Mutex
	joined bool
}

func newTraining(url, auth, trainee, name, team string) *training {
	if auth == "" {
		auth = "Test role=trainer"
	}
	return &training{url: strings.TrimRight(url, "/"), auth: auth, trainee: trainee, name: name, team: team, client: &http.Client{Timeout: 20 * time.Second}}
}

// command calls a command of the Training module through the engine's API.
func (t *training) command(ctx context.Context, path string, args map[string]any) error {
	body, _ := json.Marshal(args)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url+"/api/"+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", t.auth)
	resp, err := t.client.Do(req)
	if err != nil {
		return fmt.Errorf("training: %s: %w", path, err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("training: %s: %s: %s", path, resp.Status, strings.TrimSpace(string(out)))
	}
	var res struct {
		Status string `json:"status"`
		Errors []struct {
			Name string `json:"name"`
		} `json:"errors"`
	}
	if json.Unmarshal(out, &res) == nil && res.Status == "rejected" && len(res.Errors) > 0 {
		return fmt.Errorf("training: %s: %s", path, res.Errors[0].Name)
	}
	return nil
}

// join adds the trainee and publishes the model's courses, once.
func (t *training) join(ctx context.Context, courses []reasonr.Course) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.joined {
		return nil
	}
	if err := t.command(ctx, "Training.Trainee/"+t.trainee+"/Join", map[string]any{"traineeName": t.name, "teamName": t.team}); err != nil {
		return err
	}
	for _, c := range courses {
		if err := t.command(ctx, "Training.Course/"+c.Name+"/Publish", map[string]any{"forRoleName": c.Role, "titles": c.Lessons}); err != nil {
			return err
		}
	}
	t.joined = true
	return nil
}

// record writes an attempt at a lesson.
func (t *training) record(ctx context.Context, course, lesson string, passed bool, mistakes int) error {
	return t.command(ctx, "Training.Attempt/Record", map[string]any{
		"who": t.trainee, "courseName": course, "lessonTitle": lesson, "isExam": false, "hasPassed": passed, "mistakeCount": mistakes,
	})
}
