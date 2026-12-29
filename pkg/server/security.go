package server

import (
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"slices"

	"github.com/labstack/echo/v4"
)

func sameOrigin() echo.MiddlewareFunc {
	var protection http.CrossOriginProtection
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			// GET can initialize tool processes, so even safe methods need checking.
			req := *c.Request()
			req.Method = http.MethodPost
			if err := protection.Check(&req); err != nil {
				return echo.NewHTTPError(http.StatusForbidden, err.Error())
			}
			return next(c)
		}
	}
}

func requireJSON(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		mediaType, params, err := mime.ParseMediaType(c.Request().Header.Get(echo.HeaderContentType))
		if err != nil || mediaType != echo.MIMEApplicationJSON {
			return echo.NewHTTPError(http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		}
		// Echo's binder matches media types case-sensitively.
		c.Request().Header.Set(echo.HeaderContentType, mime.FormatMediaType(mediaType, params))
		return next(c)
	}
}

// decodePathParams gives handlers decoded path parameters however the client
// escaped the path. Echo routes on URL.RawPath when it is set, which leaves the
// parameters escaped. Otherwise it routes on the already decoded URL.Path, and
// decoding again would corrupt values containing a literal "%".
func decodePathParams(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		if c.Request().URL.RawPath == "" {
			return next(c)
		}
		values := slices.Clone(c.ParamValues())
		for i, value := range values {
			decoded, err := url.PathUnescape(value)
			if err != nil {
				return echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("invalid path parameter: %v", err))
			}
			values[i] = decoded
		}
		c.SetParamValues(values...)
		return next(c)
	}
}
