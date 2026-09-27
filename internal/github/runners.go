package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"

	"github.com/fastcode/lantern/internal/core"
)

// ListRunners returns every self-hosted runner registered on the repository,
// following pagination.
func (c *Client) ListRunners(ctx context.Context) ([]core.GitHubRunner, error) {
	var out []core.GitHubRunner
	next := c.repoPath("/actions/runners?per_page=100")
	for next != "" {
		var page struct {
			Runners []struct {
				ID     int64  `json:"id"`
				Name   string `json:"name"`
				Status string `json:"status"`
				Busy   bool   `json:"busy"`
				Labels []struct {
					Name string `json:"name"`
				} `json:"labels"`
			} `json:"runners"`
		}
		resp, err := c.getJSON(ctx, next, &page)
		if err != nil {
			return nil, fmt.Errorf("list runners: %w", err)
		}
		for _, r := range page.Runners {
			gr := core.GitHubRunner{ID: r.ID, Name: r.Name, Status: r.Status, Busy: r.Busy}
			for _, l := range r.Labels {
				gr.Labels = append(gr.Labels, l.Name)
			}
			out = append(out, gr)
		}
		next = nextLink(resp.header)
	}
	return out, nil
}

// DeleteRunner removes a runner registration. Deleting a runner that no
// longer exists succeeds.
func (c *Client) DeleteRunner(ctx context.Context, id int64) error {
	_, err := c.do(ctx, http.MethodDelete, c.repoPath("/actions/runners/"+strconv.FormatInt(id, 10)), nil)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return fmt.Errorf("delete runner %d: %w", id, err)
	}
	return nil
}

// variableNameRe matches GitHub's rules for Actions variable names.
var variableNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ListVariables returns all repository Actions variables.
func (c *Client) ListVariables(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	next := c.repoPath("/actions/variables?per_page=30")
	for next != "" {
		var page struct {
			Variables []struct {
				Name  string `json:"name"`
				Value string `json:"value"`
			} `json:"variables"`
		}
		resp, err := c.getJSON(ctx, next, &page)
		if err != nil {
			return nil, fmt.Errorf("list variables: %w", err)
		}
		for _, v := range page.Variables {
			out[v.Name] = v.Value
		}
		next = nextLink(resp.header)
	}
	return out, nil
}

// SetVariable creates or updates a repository Actions variable.
func (c *Client) SetVariable(ctx context.Context, name, value string) error {
	if !variableNameRe.MatchString(name) {
		return fmt.Errorf("github: invalid variable name %q", name)
	}
	body := map[string]string{"name": name, "value": value}
	_, err := c.do(ctx, http.MethodPost, c.repoPath("/actions/variables"), body)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusConflict {
		_, err = c.do(ctx, http.MethodPatch, c.repoPath("/actions/variables/"+url.PathEscape(name)), body)
	}
	if err != nil {
		return fmt.Errorf("set variable %s: %w", name, err)
	}
	return nil
}

// DeleteVariable removes a repository Actions variable. Deleting a variable
// that does not exist succeeds.
func (c *Client) DeleteVariable(ctx context.Context, name string) error {
	if !variableNameRe.MatchString(name) {
		return fmt.Errorf("github: invalid variable name %q", name)
	}
	_, err := c.do(ctx, http.MethodDelete, c.repoPath("/actions/variables/"+url.PathEscape(name)), nil)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return fmt.Errorf("delete variable %s: %w", name, err)
	}
	return nil
}
