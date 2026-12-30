package caldav

import (
	"context"
	"encoding/json"
	"fmt"
	"luna-backend/auth"
	"luna-backend/constants"
	"luna-backend/errors"
	supplementary_caldav "luna-backend/protocols/caldav/internal"
	"luna-backend/types"
	"net/http"
	"strings"

	"github.com/emersion/go-webdav/caldav"
)

type CaldavSource struct {
	id       types.ID
	name     string
	settings *CaldavSourceSettings
	auth     types.AuthMethod
	client   *caldav.Client `json:"-"`
	ctx      context.Context
}

type CaldavSourceSettings struct {
	Url *types.Url `json:"url"`
}

func (settings *CaldavSourceSettings) GetBytes() []byte {
	bytes, err := json.Marshal(settings)
	if err != nil {
		panic(err)
	}
	return bytes
}

func (source *CaldavSource) GetType() string {
	return constants.SourceCaldav
}

func (source *CaldavSource) GetId() types.ID {
	return source.id
}

func (source *CaldavSource) GetName() string {
	return source.name
}

func (source *CaldavSource) GetAuth() types.AuthMethod {
	return source.auth
}

func (source *CaldavSource) GetSettings() types.SourceSettings {
	return source.settings
}

func (source *CaldavSource) CanAddCalendars() bool {
	return true
}

func NewCaldavSource(name string, url *types.Url, auth types.AuthMethod) *CaldavSource {
	return &CaldavSource{
		id:   types.EmptyId(), // Placeholder until the database assigns an ID
		name: name,
		auth: auth,
		settings: &CaldavSourceSettings{
			Url: url,
		},
	}
}

func PackCaldavSource(id types.ID, name string, settings *CaldavSourceSettings, auth types.AuthMethod) *CaldavSource {
	return &CaldavSource{
		id:       id,
		name:     name,
		settings: settings,
		auth:     auth,
	}
}

// Some proxy configurations convert strong etags to weak etags
// However, go-webdav does not support weak etags
// This HTTP client wrapper optimistically converts all etags to strong ones
// https://github.com/Opisek/luna/issues/40
type weakEtagHttpClient struct {
	baseClient types.HttpClientInterface
}

func normalizeETag(etag string) (string, error) {
	etag = strings.TrimSpace(etag)
	if etag == "" {
		return "", nil
	}
	// strip the weak etag specifier and any whitespace
	if strings.HasPrefix(etag, "W/") {
		etag = strings.TrimSpace(etag[2:])
	}

	// make sure the etag is actually a valid format
	if len(etag) < 2 || etag[0] != '"' || etag[len(etag)-1] != '"' || strings.Contains(etag[1:len(etag)-1], "\"") {
		return "", fmt.Errorf("caldav: invalid ETag %q", etag)
	}

	return etag, nil
}

func (client weakEtagHttpClient) Do(req *http.Request) (*http.Response, error) {
	res, err := client.baseClient.Do(req)
	if err != nil {
		return nil, err
	}

	originalEtag := res.Header.Get("ETag")

	if len(originalEtag) == 0 {
		return res, nil
	}

	strongEtag, err := normalizeETag(originalEtag)

	if err != nil {
		return nil, err
	}

	res.Header.Set("ETag", strongEtag)

	return res, nil
}

func (source *CaldavSource) getClient() (*caldav.Client, *errors.ErrorTrace) {
	if source.client == nil {
		var err error
		source.client, err = caldav.NewClient(
			weakEtagHttpClient{source.auth.HttpClient()},
			source.settings.Url.URL().String(),
		)

		if err != nil {
			return nil, errors.New().Status(http.StatusInternalServerError).
				AddErr(errors.LvlDebug, err).
				Append(errors.LvlWordy, "Could not create CalDAV client")
		}
	}
	return source.client, nil
}

func (source *CaldavSource) GetCalendars(q types.DatabaseQueries) ([]types.Calendar, *errors.ErrorTrace) {
	client, tr := source.getClient()
	if tr != nil {
		return nil, tr
	}

	cals, err := client.FindCalendars(q.GetContext(), "")
	if err != nil {
		return nil, errors.InterpretRemoteError(errors.New().AddErr(errors.LvlDebug, err), "source", "CalDAV source").
			Append(errors.LvlBroad, "Could not get calendars")
	}

	result := make([]types.Calendar, len(cals))
	for i, calendar := range cals {
		converted, err := source.calendarFromCaldav(calendar)
		if err != nil {
			return nil, err.
				Append(errors.LvlBroad, "Could not get calendars")
		}

		casted := (types.Calendar)(converted)

		result[i] = casted
	}

	return result, nil
}

func (source *CaldavSource) GetCalendar(settings types.CalendarSettings, q types.DatabaseQueries) (types.Calendar, *errors.ErrorTrace) {
	caldavSettings := settings.(*CaldavCalendarSettings)

	client, tr := source.getClient()
	if tr != nil {
		return nil, tr
	}

	cals, err := client.FindCalendars(q.GetContext(), caldavSettings.Url.Path)
	if err != nil {
		return nil, errors.InterpretRemoteError(errors.New().AddErr(errors.LvlDebug, err), "source", "CalDAV source").
			Append(errors.LvlBroad, "Could not get calendar")
	}

	if len(cals) == 0 {
		return nil, errors.New().Status(http.StatusNotFound).
			Append(errors.LvlBroad, "Calendar not found").
			AltStr(errors.LvlBroad, "Could not get calendar")
	}

	if len(cals) > 1 {
		return nil, errors.New().Status(http.StatusInternalServerError).
			Append(errors.LvlWordy, "expected exactly one calendar, got %v", len(cals)).
			Append(errors.LvlBroad, "Could not get calendar")
	}

	convertedCal, tr := source.calendarFromCaldav(cals[0])
	if tr != nil {
		return nil, tr.
			Append(errors.LvlBroad, "Could not get calendar")
	}

	castedCal := (types.Calendar)(convertedCal)

	return castedCal, nil
}

func (source *CaldavSource) AddCalendar(name string, desc string, color *types.Color, q types.DatabaseQueries) (types.Calendar, *errors.ErrorTrace) {
	url, tr := supplementary_caldav.MkCol(source.settings.Url, name, desc, color, source.auth, source.ctx)
	if tr != nil {
		return nil, tr.
			Append(errors.LvlBroad, "Could not create calendar")
	}

	cal, tr := source.GetCalendar(&CaldavCalendarSettings{Url: url}, q)
	if tr != nil {
		return nil, tr.
			Append(errors.LvlDebug, "Could not fetch newly created calendar from %v", url.String()).
			AltStr(errors.LvlBroad, "Could not fetch newly created calendar")
	}

	return cal, nil
}

func (source *CaldavSource) EditCalendar(calendar types.Calendar, name string, desc string, color *types.Color, override bool, q types.DatabaseQueries) (types.Calendar, *errors.ErrorTrace) {
	if override {
		anyOverrides := false
		if name != "" {
			calendar.SetName(name)
			anyOverrides = true
		}
		if desc != "" {
			calendar.SetDesc(desc)
			anyOverrides = true
		}
		if color != nil && !color.IsEmpty() {
			calendar.SetColor(color)
			anyOverrides = true
		}

		if anyOverrides {
			q.SetCalendarOverrides(calendar.GetId(), name, desc, color)
			return calendar, nil
		} else {
			q.DeleteCalendarOverrides(calendar.GetId())
			return source.GetCalendar(calendar.GetSettings(), q)
		}
	} else {
		caldavCalendarSettings := calendar.GetSettings().(*CaldavCalendarSettings)

		tr := supplementary_caldav.PropPatch(source.settings.Url, caldavCalendarSettings.Url, name, desc, color, source.auth, source.ctx)
		if tr != nil {
			return nil, tr.
				Append(errors.LvlBroad, "Could not update calendar %v", calendar.GetId()).
				Append(errors.LvlBroad, "Could not update calendar")
		}

		cal, tr := source.GetCalendar(caldavCalendarSettings, q)
		if tr != nil {
			return nil, tr.
				Append(errors.LvlBroad, "Could not fetch updated calendar %v", calendar.GetId()).
				AltStr(errors.LvlDebug, "Could not fetch updated calendar")
		}

		return cal, nil
	}
}

func (source *CaldavSource) DeleteCalendar(calendar types.Calendar, q types.DatabaseQueries) *errors.ErrorTrace {
	settings := calendar.GetSettings().(*CaldavCalendarSettings)

	err := source.client.RemoveAll(q.GetContext(), settings.Url.Path, nil)
	if err != nil {
		return errors.InterpretRemoteError(errors.New().AddErr(errors.LvlDebug, err), "calendar", "CalDAV calendar").
			Append(errors.LvlBroad, "Could not delete event")
	}

	return nil
}

func (source *CaldavSource) Cleanup(_ types.DatabaseQueries) *errors.ErrorTrace { return nil }

func (source *CaldavSource) SupplyContext(ctx context.Context) {
	if source.auth.GetType() == constants.AuthOauth {
		source.auth.(*auth.OauthAuth).SupplyContext(ctx)
	}
	source.ctx = ctx
}
