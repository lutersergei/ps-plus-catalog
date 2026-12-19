package scores

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHLTBClient_Lookup(t *testing.T) {
	t.Parallel()
	const hit = `{"data":[{"game_name":"BALL x PIT","game_id":123,"comp_plus":90128,"review_score":82}]}`
	for _, tc := range []struct {
		name    string
		body    string
		status  int
		wantErr string
	}{
		{"поиск по токену возвращает длительность и рейтинг", hit, 200, ""},
		{"при истечении токена повторяет поиск один раз", hit, 401, ""},
		{"пустая выдача не доказывает отсутствие игры", `{"data":[]}`, 200, ""},
		{"изменение формата не считается пустой выдачей", `{}`, 200, "hltb"},
		{"HTML вместо данных не считается промахом", `<html>Client Challenge</html>`, 200, "hltb"},
		{"удалённый адрес поиска не требует нового токена", ``, 404, "404"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			inits, searches := 0, 0
			client := NewHLTBClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if !strings.HasPrefix(r.UserAgent(), "PS-Extra/") {
					return testHTTPResponse(200, `<html>Client Challenge</html>`), nil
				}
				switch r.Method + " " + r.URL.Path {
				case "GET /api/search/site/init":
					inits++
					return testHTTPResponse(200, `{"token":"test-session"}`), nil
				case "POST /api/search/site":
					searches++
					if r.Header.Get("x-auth-token") != "test-session" || searches == 1 && tc.status == 401 {
						return testHTTPResponse(401, ""), nil
					}
					if tc.status != 404 {
						return testHTTPResponse(200, tc.body), nil
					}
				}
				return testHTTPResponse(404, ""), nil
			})})
			result, found, conclusive, err := client.Lookup(t.Context(), "BALL x PIT")
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.False(t, conclusive)
				require.Equal(t, 1, inits)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.body == hit, found)
			require.Equal(t, found, conclusive)
			if found {
				require.Equal(t, HLTBResult{MainExtraSeconds: 90128, Rating: 82, GameID: 123, PageURL: "https://howlongtobeat.com/game/123"}, result)
			}
			if tc.status == 401 {
				require.Equal(t, 2, inits)
			}
		})
	}
}
