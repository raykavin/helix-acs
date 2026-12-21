package cwmp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/raykavin/helix-acs/internal/datamodel"
	"github.com/raykavin/helix-acs/internal/device"
	"github.com/raykavin/helix-acs/internal/schema"
	"github.com/raykavin/helix-acs/internal/task"
	"github.com/stretchr/testify/require"
)

type refreshQueue struct {
	task.Queue
	pending bool
}

func (q *refreshQueue) ConsumeSummon(context.Context, string) (bool, error) {
	pending := q.pending
	q.pending = false
	return pending, nil
}
func (q *refreshQueue) DequeuePending(context.Context, string) ([]*task.Task, error) {
	return []*task.Task{{ID: "queued", Type: task.TypeReboot}}, nil
}

type refreshDevices struct{ device.Service }

func (refreshDevices) UpsertFromInform(_ context.Context, req *device.UpsertRequest) (*device.Device, error) {
	return &device.Device{Serial: req.Serial}, nil
}

func TestFullRefreshAcknowledgesInformBeforeDiscovery(t *testing.T) {
	q := &refreshQueue{pending: true}
	h := NewHandler(refreshDevices{}, q, &mockLogger{}, "", "", "", time.Minute, schema.NewRegistry(), nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/acs", strings.NewReader(informXML)))
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), "InformResponse")
	require.NotContains(t, w.Body.String(), "GetParameterNames")
	require.False(t, q.pending)
	sess := h.sessionMgr.GetBySerial("SN123456")
	require.NotNil(t, sess)
	require.Len(t, sess.pendingTasks, 1)
	require.Equal(t, "queued", sess.pendingTasks[0].ID)
	require.NotNil(t, sess.mapper)

	req := httptest.NewRequest(http.MethodPost, "/acs", nil)
	req.AddCookie(w.Result().Cookies()[0])
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	require.Contains(t, w.Body.String(), "GetParameterNames")
	require.Contains(t, w.Body.String(), "<ParameterPath>Device.</ParameterPath>")
}

func TestShippedDrivers(t *testing.T) {
	reg := schema.NewRegistry()
	require.NoError(t, reg.LoadDir("../../schemas"))
	drivers := schema.NewDeviceDriverRegistry()
	require.NoError(t, drivers.LoadDir("../../schemas"))
	for _, tc := range []struct{ vendor, model, standard string }{
		{"C-DATA", "", "tr098"}, {"FiberHome", "", "tr098"}, {"Huawei", "", "tr098"}, {"ZTE", "", "tr098"},
		{"Ruijie", "", "tr181"}, {"TP-Link", "", "tr181"}, {"TP-Link", "XC220-G3", "tr181"},
	} {
		t.Run(tc.vendor+tc.model, func(t *testing.T) {
			d := drivers.Resolve(tc.vendor, tc.model, tc.standard)
			require.NotNil(t, d)
			require.Equal(t, tc.model, d.DeviceModel)
			require.NotNil(t, d.GetProvisionFlow("wan_pppoe_update"))
			require.NotNil(t, d.GetProvisionFlow("wan_pppoe_update_vlan"))
			name := schema.NewResolver(reg).Resolve(tc.vendor, tc.model, tc.standard)
			m := schema.NewSchemaMapper(reg, name, datamodel.DiscoverInstances(nil))
			require.NotNil(t, m)
			const ssid = "lab-{password}-soap:&"
			params, err := buildWiFiParamsFromDriverFlow(&task.Task{}, d, m, task.WiFiPayload{Band: "2.4", SSID: ssid, Password: "test-pass"})
			require.NoError(t, err)
			require.Equal(t, ssid, params[m.WiFiSSIDPath(0)])
			require.NotContains(t, params, "")
			raw, err := BuildSetParameterValues("wifi", params)
			require.NoError(t, err)
			env, err := ParseEnvelope(raw)
			require.NoError(t, err)
			require.NotNil(t, env.Body.SetParameterValues)
			values := map[string]string{}
			for _, p := range env.Body.SetParameterValues.ParameterList.ParameterValueStructs {
				values[p.Name] = p.Value.Data
			}
			require.Equal(t, ssid, values[m.WiFiSSIDPath(0)])
		})
	}
}

func TestTransferCompleteAcknowledgement(t *testing.T) {
	h := Handler{log: &mockLogger{}}
	data, err := h.handleTransferComplete(context.Background(), &Envelope{Header: Header{ID: &HdrID{Value: "transfer"}}, Body: Body{TransferComplete: &TransferComplete{}}})
	require.NoError(t, err)
	require.Contains(t, string(data), "cwmp:TransferCompleteResponse")
	require.Contains(t, string(data), ">transfer</")
}

func TestCredentialUpdatePreservesIPMode(t *testing.T) {
	reg := schema.NewRegistry()
	require.NoError(t, reg.LoadDir("../../schemas"))
	drivers := schema.NewDeviceDriverRegistry()
	require.NoError(t, drivers.LoadDir("../../schemas"))
	for _, tc := range []struct{ vendor, standard string }{
		{"C-DATA", "tr098"}, {"FiberHome", "tr098"}, {"Huawei", "tr098"}, {"ZTE", "tr098"},
		{"Ruijie", "tr181"}, {"TP-Link", "tr181"},
	} {
		t.Run(tc.vendor, func(t *testing.T) {
			d := drivers.Resolve(tc.vendor, "", tc.standard)
			require.NotNil(t, d)
			im := datamodel.InstanceMap{WANDeviceIdx: 1, WANConnDevIdx: 2, WANPPPConnIdx: 3}
			if tc.standard == "tr181" {
				im = datamodel.InstanceMap{WANIPIfaceIdx: 2, PPPIfaceIdx: 3}
			}
			name := schema.NewResolver(reg).Resolve(tc.vendor, "", tc.standard)
			m := schema.NewSchemaMapper(reg, name, im)
			sess := &Session{driver: d, mapper: m, instanceMap: im}
			h := &Handler{log: &mockLogger{}}
			w := httptest.NewRecorder()
			update := &task.Task{ID: "update", Type: task.TypeWAN, Payload: []byte(`{"connection_type":"pppoe","username":"test-user"}`)}
			_, err := h.executeTask(context.Background(), update, m, sess, w)
			require.NoError(t, err)
			xml := w.Body.String()
			require.Contains(t, xml, "test-user")
			for _, unexpected := range []string{"{", ".Password<", ".IPv6Enable<", "IPMode<"} {
				require.NotContains(t, xml, unexpected)
			}
		})
	}
}

func TestDiscoveryCredentialFilter(t *testing.T) {
	for _, name := range []string{"Device.PPP.Interface.1.Password", "Device.WiFi.AccessPoint.1.Security.KeyPassphrase", "InternetGatewayDevice.ManagementServer.ConnectionRequestPassword", "X_CMS_Password"} {
		require.True(t, isCredentialPath(name))
	}
	require.False(t, isCredentialPath("Device.WiFi.SSID.1.SSID"))
}
