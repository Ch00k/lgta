package forge

import "testing"

// TestClaimHolder checks who gets a review, for every order in which statuses can be on a commit.
func TestClaimHolder(t *testing.T) {
	const pending, success, failure = StatusPending, StatusSuccess, StatusFailure

	tests := map[string]struct {
		states   []StatusState // with the IDs 1, 2, ...
		leftover int64
		want     int64
	}{
		"nothing":                          {nil, 0, 0},
		"one":                              {[]StatusState{pending}, 0, 1},
		"two at once":                      {[]StatusState{pending, pending}, 0, 1},
		"after a review":                   {[]StatusState{pending, success, pending, pending}, 0, 3},
		"after a failure":                  {[]StatusState{pending, failure, pending}, 0, 3},
		"the other has finished":           {[]StatusState{pending, pending, success}, 0, 3},
		"the leftover does not count":      {[]StatusState{pending, pending, pending}, 1, 2},
		"nor do those before it":           {[]StatusState{pending, pending, pending, pending}, 2, 3},
		"only the leftover":                {[]StatusState{pending}, 1, 0},
		"a review finished after leftover": {[]StatusState{pending, success}, 1, 2},
	}

	for name, test := range tests {
		var statuses []Status
		// The newest comes first, as on GitHub.
		for i := len(test.states); i > 0; i-- {
			statuses = append(statuses, Status{ID: int64(i), State: test.states[i-1]})
		}

		if got := ClaimHolder(statuses, test.leftover); got.ID != test.want {
			t.Errorf("%s: got %+v, want the ID %d", name, got, test.want)
		}
	}
}

// TestStatusFor checks which status counts for a change when another one has the same head.
func TestStatusFor(t *testing.T) {
	const (
		own   = "https://example.com/7"
		other = "https://example.com/71"
	)

	pending := Status{State: StatusPending}
	done := func(address string) Status { return Status{State: StatusSuccess, TargetURL: address} }

	tests := map[string]struct {
		statuses []Status // with the IDs 1, 2, ...
		want     int64
	}{
		"nothing":                          {nil, 0},
		"a review":                         {[]Status{pending, done(own + "#1")}, 2},
		"without a link":                   {[]Status{done(own), done("")}, 2},
		"only of the other":                {[]Status{pending, done(other + "#1")}, 0},
		"below that of the other":          {[]Status{done(own), pending, done(other)}, 1},
		"a review runs for either of them": {[]Status{done(own), done(other), pending}, 3},
	}

	for name, test := range tests {
		var statuses []Status

		for i, status := range test.statuses {
			status.ID = int64(i + 1)
			statuses = append(statuses, status)
		}

		if got := StatusFor(Change{URL: own}, statuses); got.ID != test.want {
			t.Errorf("%s: got %+v, want the ID %d", name, got, test.want)
		}
	}
}

// TestShortText checks that a text is cut by characters and keeps within the limit.
func TestShortText(t *testing.T) {
	for text, want := range map[string]string{
		"":              "",
		"12 findings":   "12 findings",
		"12 findings!":  "12 findi...",
		"żółć żółć żół": "żółć żół...",
	} {
		if got := ShortText(text, 11); got != want {
			t.Errorf("%q became %q, want %q", text, got, want)
		}
	}
}
