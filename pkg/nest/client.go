package nest

import (
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/rtsp"
	"github.com/AlexxIT/go2rtc/pkg/webrtc"
	pion "github.com/pion/webrtc/v4"
)

type WebRTCClient struct {
	conn      *webrtc.Conn
	api       *API
	stream    *Stream
	keepalive *session
}

type RTSPClient struct {
	conn      *rtsp.Conn
	api       *API
	stream    *Stream
	keepalive *session
}

func Dial(rawURL string) (core.Producer, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}

	query := u.Query()
	cliendID := query.Get("client_id")
	cliendSecret := query.Get("client_secret")
	refreshToken := query.Get("refresh_token")
	projectID := query.Get("project_id")
	deviceID := query.Get("device_id")

	if cliendID == "" || cliendSecret == "" || refreshToken == "" || projectID == "" || deviceID == "" {
		return nil, errors.New("nest: wrong query")
	}

	maxRetries := 3
	retryDelay := time.Second * 30

	var nestAPI *API
	var lastErr error

	for attempt := 0; attempt < maxRetries; attempt++ {
		nestAPI, err = NewAPI(cliendID, cliendSecret, refreshToken)
		if err == nil {
			break
		}
		lastErr = err
		if attempt < maxRetries-1 {
			time.Sleep(retryDelay)
			retryDelay *= 2 // exponential backoff
		}
	}

	if nestAPI == nil {
		return nil, lastErr
	}

	protocols := strings.Split(query.Get("protocols"), ",")
	if len(protocols) > 0 && protocols[0] == "RTSP" {
		return rtspConn(nestAPI, rawURL, projectID, deviceID)
	}

	// Default to WEB_RTC for backwards compataiility
	return rtcConn(nestAPI, rawURL, projectID, deviceID)
}

func (c *WebRTCClient) GetMedias() []*core.Media {
	return c.conn.GetMedias()
}

func (c *WebRTCClient) GetTrack(media *core.Media, codec *core.Codec) (*core.Receiver, error) {
	return c.conn.GetTrack(media, codec)
}

func (c *WebRTCClient) AddTrack(media *core.Media, codec *core.Codec, track *core.Receiver) error {
	return c.conn.AddTrack(media, codec, track)
}

func (c *WebRTCClient) Start() error {
	c.keepalive = c.api.keepAlive(c.stream)
	return c.conn.Start()
}

func (c *WebRTCClient) Stop() error {
	c.keepalive.Stop()
	return c.conn.Stop()
}

func (c *WebRTCClient) MarshalJSON() ([]byte, error) {
	return c.conn.MarshalJSON()
}

// Google answers a switched-off camera with 400 FAILED_PRECONDITION on every
// GenerateWebRtcStream, and each of those calls counts against the project's
// per-minute command quota. A dashboard that polls a few off cameras every
// ten seconds is enough to earn 429s for every camera, and ExchangeSDP then
// sleeps 30 s before retrying. Remember a definitive answer per device for a
// short while so repeated dials of an off camera fail instantly without a
// round trip, and let the fallback source take over.
const definitiveErrorTTL = 60 * time.Second

var (
	definitiveMu     sync.Mutex
	definitiveErrors = map[string]definitiveError{}
)

type definitiveError struct {
	err   error
	until time.Time
}

// isDeviceAnswer reports whether an error is Google's verdict on the device
// (400 camera off, 404 unknown) rather than a quota or local throttling
// answer that says nothing about the camera.
func isDeviceAnswer(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Code >= 400 && se.Code < 500 && se.Code != 429
}

func recentDefinitiveError(deviceID string) error {
	definitiveMu.Lock()
	defer definitiveMu.Unlock()
	if d, ok := definitiveErrors[deviceID]; ok {
		if time.Now().Before(d.until) {
			return d.err
		}
		delete(definitiveErrors, deviceID)
	}
	return nil
}

func rememberDefinitiveError(deviceID string, err error) {
	definitiveMu.Lock()
	definitiveErrors[deviceID] = definitiveError{err: err, until: time.Now().Add(definitiveErrorTTL)}
	definitiveMu.Unlock()
}

func rtcConn(nestAPI *API, rawURL, projectID, deviceID string) (*WebRTCClient, error) {
	maxRetries := 3
	retryDelay := time.Second * 30
	var lastErr error

	for attempt := 0; attempt < maxRetries; attempt++ {
		rtcAPI, err := webrtc.NewAPI()
		if err != nil {
			return nil, err
		}

		conf := pion.Configuration{}
		pc, err := rtcAPI.NewPeerConnection(conf)
		if err != nil {
			return nil, err
		}

		conn := webrtc.NewConn(pc)
		conn.FormatName = "nest/webrtc"
		conn.Mode = core.ModeActiveProducer
		conn.Protocol = "http"
		conn.URL = rawURL

		// https://developers.google.com/nest/device-access/traits/device/camera-live-stream#generatewebrtcstream-request-fields
		medias := []*core.Media{
			{Kind: core.KindAudio, Direction: core.DirectionRecvonly},
			{Kind: core.KindVideo, Direction: core.DirectionRecvonly},
			{Kind: "app"}, // important for Nest
		}

		// 3. Create offer with candidates
		offer, err := conn.CreateCompleteOffer(medias)
		if err != nil {
			_ = conn.Close()
			return nil, err
		}

		// 4. Exchange SDP via Hass
		if err := recentDefinitiveError(deviceID); err != nil {
			return nil, err
		}

		answer, stream, err := nestAPI.ExchangeSDP(projectID, deviceID, offer)
		if err != nil {
			// Close the failed connection before retrying to release ICE resources.
			_ = conn.Close()
			lastErr = err
			// a switched-off camera (400 FAILED_PRECONDITION) or an unknown
			// device (404) will not change within the 90s retry window
			if !retryable(err) {
				if isDeviceAnswer(err) {
					rememberDefinitiveError(deviceID, err)
				}
				return nil, err
			}
			if attempt < maxRetries-1 {
				time.Sleep(retryDelay)
				retryDelay *= 2
				continue
			}
			return nil, err
		}

		// 5. Set answer with remote medias
		if err = conn.SetAnswer(answer); err != nil {
			_ = conn.Close()
			return nil, err
		}

		return &WebRTCClient{conn: conn, api: nestAPI, stream: stream}, nil
	}

	return nil, lastErr
}

func rtspConn(nestAPI *API, rawURL, projectID, deviceID string) (*RTSPClient, error) {
	rtspURL, stream, err := nestAPI.GenerateRtspStream(projectID, deviceID)
	if err != nil {
		return nil, err
	}

	rtspClient := rtsp.NewClient(rtspURL)
	if err := rtspClient.Dial(); err != nil {
		return nil, err
	}
	if err := rtspClient.Describe(); err != nil {
		_ = rtspClient.Close()
		return nil, err
	}

	return &RTSPClient{conn: rtspClient, api: nestAPI, stream: stream}, nil
}

func (c *RTSPClient) GetMedias() []*core.Media {
	result := c.conn.GetMedias()
	return result
}

func (c *RTSPClient) GetTrack(media *core.Media, codec *core.Codec) (*core.Receiver, error) {
	return c.conn.GetTrack(media, codec)
}

func (c *RTSPClient) Start() error {
	c.keepalive = c.api.keepAlive(c.stream)
	return c.conn.Start()
}

func (c *RTSPClient) Stop() error {
	c.keepalive.Stop()
	_ = c.api.StopRTSPStream(c.stream)
	return c.conn.Stop()
}

func (c *RTSPClient) MarshalJSON() ([]byte, error) {
	return c.conn.MarshalJSON()
}
