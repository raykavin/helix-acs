package cwmp

import (
	"bytes"
	"context"
	"encoding/json"

	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/raykavin/helix-acs/internal/datamodel"
	"github.com/raykavin/helix-acs/internal/device"
	"github.com/raykavin/helix-acs/internal/logger"

	"github.com/raykavin/helix-acs/internal/schema"
	"github.com/raykavin/helix-acs/internal/task"
)

type SessionState int

const (
	StateNew        SessionState = iota // freshly created, no Inform yet
	StateInform                         // Inform received and processed
	StateProcessing                     // executing pending tasks
	StateDone                           // session complete
)

// wifiSSIDBandHintsFromYAML converts driver WiFi SSID→band YAML into runtime hints.
func wifiSSIDBandHintsFromYAML(y *schema.WiFiSSIDBandWithoutLowerLayersYAML) *datamodel.WiFiSSIDBandWithoutLowerLayersHints {
	if y == nil {
		return nil
	}
	strategy := strings.TrimSpace(y.Strategy)
	h := &datamodel.WiFiSSIDBandWithoutLowerLayersHints{Strategy: strategy}
	if strategy == "explicit" && len(y.Explicit) > 0 {
		h.ExplicitSSIDBand = make(map[int]int)
		for bandStr, ssids := range y.Explicit {
			band, err := strconv.Atoi(strings.TrimSpace(bandStr))
			if err != nil {
				continue
			}
			for _, ssidIdx := range ssids {
				if ssidIdx < 1 {
					continue
				}
				h.ExplicitSSIDBand[ssidIdx] = band
			}
		}
	}
	return h
}

// discoveryHintsFromDriver builds datamodel.DiscoveryHints from a loaded driver.
func discoveryHintsFromDriver(drv *schema.DeviceDriver) *datamodel.DiscoveryHints {
	if drv == nil {
		return nil
	}

	// Derive the TR-098 VLAN path suffix from wan_vlan_path by taking the
	// last ".ParameterName" segment. This lets the engine match any instance
	// of the parameter without knowing the concrete instance numbers up front.
	// e.g. "...WANPPPConnection.1.X_CT-COM_VLANIDMark" → ".X_CT-COM_VLANIDMark"
	vlanSuffix := ""
	if p := drv.Discovery.WANVLANPath; p != "" {
		if idx := strings.LastIndex(p, "."); idx >= 0 {
			vlanSuffix = p[idx:] // includes the leading dot
		}
	}

	return &datamodel.DiscoveryHints{
		WANTypePath:                    drv.Discovery.WANTypePath,
		WANTypeValuesWAN:               drv.Discovery.WANTypeValues.WAN,
		WANTypeValuesLAN:               drv.Discovery.WANTypeValues.LAN,
		WANServiceTypePath:             drv.Discovery.WANServiceTypePath,
		GPONEnablePath:                 drv.Discovery.GPONEnablePath,
		WANTR098VLANPathSuffix:         vlanSuffix,
		WiFiSSIDBandWithoutLowerLayers: wifiSSIDBandHintsFromYAML(drv.Discovery.WiFiSSIDBandWithoutLowerLayers),
	}
}

// Session tracks per-connection CWMP state.
type Session struct {
	ID           string
	DeviceSerial string
	State        SessionState
	CreatedAt    time.Time
	mu           sync.Mutex
	pendingTasks []*task.Task          // tasks waiting to be dispatched to the CPE
	currentTask  *task.Task            // task currently awaiting a CPE response
	mapper       datamodel.Mapper      // data-model mapper resolved during Inform
	instanceMap  datamodel.InstanceMap // instance indices discovered during Inform / summon
	driver       *schema.DeviceDriver  // YAML-driven device driver resolved during Inform

	// Port-forwarding AddObject follow-up: after receiving AddObjectResponse
	// this function is called with the new instance number to build the
	// subsequent SetParameterValues request.
	addObjFollowUp func(instanceNum int) ([]byte, error)

	// wanProvision drives the multi-step vendor-agnostic provisioning state machine.
	wanProvision *WANProvision

	// Parameter summon state.
	//
	// Full summon  (triggered periodically):
	//   phase 1 → send GetParameterNames
	//   phase 2 → receive/accumulate batched GetParameterValues, save to DB, rebuild mapper
	//
	// Targeted summon (triggered before WiFi/WAN task to refresh only relevant subtree):
	//   phase 3 → send single GetParameterValues([paths…])
	//   phase 4 → receive response → rebuild mapper, do NOT write to DB
	summonPhase       int
	summonSchemaName  string
	summonMode        string            // "ui_refresh" or "task_discovery"
	summonAllNames    []string          // full summon: leaf names from GetParameterNames
	summonBatchIdx    int               // full summon: current batch index
	summonAllParams   map[string]string // full summon: accumulated params
	summonTargetPaths []string          // targeted summon: object paths to fetch

}

func (s *Session) setState(st SessionState) {
	s.mu.Lock()
	s.State = st
	s.mu.Unlock()
}

// SessionManager manages active CWMP sessions, keyed by session ID.
type SessionManager struct {
	sessions       sync.Map
	serialSessions sync.Map // serial -> *Session
	rpcIDSessions  sync.Map // cwmp:ID (ACS request id) -> *Session

}

// NewSessionManager creates a new SessionManager.
func NewSessionManager() *SessionManager { return &SessionManager{} }

// GetOrCreate returns the Session for the given sessionID, creating a new one if needed.
func (sm *SessionManager) GetOrCreate(sessionID string) *Session {
	s := &Session{
		ID:        sessionID,
		State:     StateNew,
		CreatedAt: time.Now().UTC(),
	}
	actual, _ := sm.sessions.LoadOrStore(sessionID, s)
	return actual.(*Session)
}

// Delete removes the Session for the given sessionID.
func (sm *SessionManager) Delete(sessionID string) {
	if v, ok := sm.sessions.LoadAndDelete(sessionID); ok {
		sess := v.(*Session)
		sess.mu.Lock()
		serial := sess.DeviceSerial
		sess.mu.Unlock()
		sm.serialSessions.CompareAndDelete(serial, sess)
	}
}

// BindSerial indexes a session by device serial for reconnect continuity.
func (sm *SessionManager) BindSerial(serial string, s *Session) {
	if serial == "" || s == nil {
		return
	}
	sm.serialSessions.Store(serial, s)
}

// GetBySerial returns the last seen session for a device serial.
func (sm *SessionManager) GetBySerial(serial string) *Session {
	if serial == "" {
		return nil
	}
	if v, ok := sm.serialSessions.Load(serial); ok {
		if s, ok := v.(*Session); ok {
			return s
		}
	}
	return nil
}

// BindRPCID indexes an outbound ACS RPC ID to its owning session so that
// subsequent CPE responses can be matched even when CPE rotates HTTP cookies.
func (sm *SessionManager) BindRPCID(id string, s *Session) {
	if id == "" || s == nil {
		return
	}
	sm.rpcIDSessions.Store(id, s)
}

// TakeByRPCID returns and removes a session binding for a cwmp:ID.
func (sm *SessionManager) TakeByRPCID(id string) *Session {
	if id == "" {
		return nil
	}
	v, ok := sm.rpcIDSessions.LoadAndDelete(id)
	if !ok {
		return nil
	}
	s, _ := v.(*Session)
	return s
}

// Cleanup removes expired sessions and stale secondary indexes.
func (sm *SessionManager) Cleanup() {
	cutoff := time.Now().UTC().Add(-30 * time.Minute)
	for _, index := range []*sync.Map{&sm.sessions, &sm.serialSessions, &sm.rpcIDSessions} {
		index.Range(func(k, v any) bool {
			if v.(*Session).CreatedAt.Before(cutoff) {
				index.CompareAndDelete(k, v)
			}
			return true
		})
	}
}

// adoptInFlightBySerial moves WAN/task in-flight state from a prior session of
// the same device serial into the current session when the CPE rotates session IDs.
func (h *Handler) adoptInFlightBySerial(serial string, current *Session) bool {
	prev := h.sessionMgr.GetBySerial(serial)
	if prev == nil || prev == current {
		return false
	}

	prev.mu.Lock()
	prevTask := prev.currentTask
	prevWAN := prev.wanProvision
	prevFollow := prev.addObjFollowUp
	prev.mu.Unlock()

	if prevTask == nil && prevWAN == nil && prevFollow == nil {
		return false
	}

	current.mu.Lock()
	if current.currentTask == nil {
		current.currentTask = prevTask
		current.wanProvision = prevWAN
		current.addObjFollowUp = prevFollow
	}
	current.mu.Unlock()

	// Clear moved state from previous session to avoid double-processing.
	prev.mu.Lock()
	prevID := prev.ID
	prev.currentTask = nil
	prev.wanProvision = nil
	prev.addObjFollowUp = nil
	prev.mu.Unlock()

	// Remove the now-empty previous session from the session map so it does
	// not hold memory until the 30-minute Cleanup timer fires.
	if prevID != "" {
		h.sessionMgr.Delete(prevID)
	}

	return true
}

// Handler implements http.Handler and manages CWMP sessions and message handling.
type Handler struct {
	deviceSvc      device.Service
	taskQueue      task.Queue
	sessionMgr     *SessionManager
	log            logger.Logger
	acsUsername    string
	acsPassword    string
	acsURL         string
	informInterval time.Duration
	schemaRegistry *schema.Registry
	schemaResolver *schema.Resolver
	driverRegistry *schema.DeviceDriverRegistry
	lastSummonTime sync.Map // serial → time.Time
}

// NewHandler creates a new CWMP Handler with the given dependencies and configuration.
func NewHandler(
	deviceSvc device.Service,
	taskQueue task.Queue,
	log logger.Logger,
	username, password, acsURL string,
	informInterval time.Duration,
	schemaReg *schema.Registry,
	driverReg *schema.DeviceDriverRegistry,
) *Handler {
	return &Handler{
		deviceSvc:      deviceSvc,
		taskQueue:      taskQueue,
		sessionMgr:     NewSessionManager(),
		log:            log,
		acsUsername:    username,
		acsPassword:    password,
		acsURL:         acsURL,
		informInterval: informInterval,
		schemaRegistry: schemaReg,
		schemaResolver: schema.NewResolver(schemaReg),
		driverRegistry: driverReg,
	}
}

// ServeHTTP implements the full CWMP session lifecycle per TR-069.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	sessionID := h.getSessionID(r)
	session := h.sessionMgr.GetOrCreate(sessionID)

	http.SetCookie(w, &http.Cookie{
		Name:     "cwmp-session",
		Value:    sessionID,
		Path:     "/",
		HttpOnly: true,
	})

	ctx := r.Context()

	body, err := io.ReadAll(r.Body)
	if err != nil {
		h.log.WithError(err).
			WithField("session", sessionID).Error("CWMP: Failed to read request body")

		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	defer r.Body.Close()

	// Empty body - CPE acknowledges the last ACS response.
	// Dispatch next pending task, or close session.
	if len(bytes.TrimSpace(body)) == 0 {
		// If summon is pending, send GetParameterNames before any real tasks.
		session.mu.Lock()
		summonPhase := session.summonPhase
		session.mu.Unlock()

		if summonPhase == 1 {
			h.sendGetParameterNamesSummon(w, session)
			return
		}
		if summonPhase == 3 {
			h.sendTargetedSummon(ctx, w, session)
			return
		}

		session.mu.Lock()
		wp := session.wanProvision
		t := session.currentTask
		var next *task.Task

		if wp != nil {
			// We have an adopted mid-flight WAN provision. Do not pop a new task.
		} else if t != nil {
			// We have an adopted simple task. Re-dispatch it.
			next = t
		} else if len(session.pendingTasks) > 0 {
			next = session.pendingTasks[0]
			session.pendingTasks = session.pendingTasks[1:]
		}
		session.mu.Unlock()

		// If a WAN provision is mid-flight, resume by resending the current step's XML.
		// (This handles the case where the CPE dropped the connection before sending the response).
		if wp != nil {
			h.log.WithField("task_id", wp.t.ID).
				WithField("step", wp.stepIndex()).
				Info("CWMP: resuming in-flight WAN provision")
			xmlBytes, err := wp.buildCurrentXML()
			if err != nil {
				h.log.WithError(err).Error("CWMP: resume WAN provision failed")
				session.mu.Lock()
				session.wanProvision = nil
				session.mu.Unlock()
				h.handleTaskResponse(ctx, w, session, nil, err.Error())
				return
			}
			h.writeSessionXML(w, session, xmlBytes)
			return
		}

		if next != nil {
			h.dispatchTask(ctx, w, session, next)
			return
		}
		session.setState(StateDone)
		h.sessionMgr.Delete(sessionID)
		w.WriteHeader(http.StatusNoContent)
		return
	}

	env, err := ParseEnvelope(body)
	if err != nil {
		h.log.WithError(err).WithField("session", sessionID).Error("CWMP: Failed to parse SOAP envelope")
		h.writeSoapFault(w, sessionID, "Client", "9003", "Invalid arguments")
		return
	}

	// CPEs that rotate cookies/session IDs between requests still echo the
	// cwmp:ID of the ACS RPC they are replying to. Prefer this binding for
	// non-Inform messages to keep multi-step provisioning state consistent.
	if env.Body.Inform == nil && env.Body.TransferComplete == nil && env.Body.GetRPCMethods == nil {
		if reqID := requestID(env); reqID != "" {
			if mapped := h.sessionMgr.TakeByRPCID(reqID); mapped != nil {
				session = mapped
			}
		}
	}

	switch {
	case env.Body.Inform != nil:
		h.handleInform(ctx, w, r, env, session)

	case env.Body.GetRPCMethods != nil:
		respXML, ferr := h.handleGetRPCMethods(ctx, env)
		if ferr != nil {
			h.log.WithError(ferr).Error("CWMP: handleGetRPCMethods")
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		writeXML(w, respXML)

	case env.Body.TransferComplete != nil:
		respXML, ferr := h.handleTransferComplete(ctx, env)
		if ferr != nil {
			h.log.WithError(ferr).Error("CWMP: handleTransferComplete")
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		writeXML(w, respXML)

	// CPE responses to ACS-initiated RPC requests
	case env.Body.SetParameterValuesResponse != nil:
		h.handleSetParamValuesResponse(ctx, w, session)

	case env.Body.GetParameterNamesResponse != nil:
		h.handleGetParameterNamesResponse(ctx, w, session, env.Body.GetParameterNamesResponse)

	case env.Body.GetParameterValuesResponse != nil:
		h.handleGetParamValuesResponse(ctx, w, session, env.Body.GetParameterValuesResponse)

	case env.Body.RebootResponse != nil:
		h.handleTaskResponse(ctx, w, session, nil, "")

	case env.Body.FactoryResetResponse != nil:
		h.handleTaskResponse(ctx, w, session, nil, "")

	case env.Body.DownloadResponse != nil:
		h.handleDownloadResponse(ctx, w, session, env.Body.DownloadResponse)

	case env.Body.AddObjectResponse != nil:
		h.handleAddObjectResponse(ctx, w, session, env.Body.AddObjectResponse)

	case env.Body.DeleteObjectResponse != nil:
		h.handleDeleteObjectResponse(ctx, w, session)

	case env.Body.Fault != nil:
		cwmpCode := env.Body.Fault.Detail.CWMPFault.FaultCode
		cwmpMsg := env.Body.Fault.Detail.CWMPFault.FaultString
		if cwmpCode == "" {
			cwmpCode = env.Body.Fault.FaultCode
			cwmpMsg = env.Body.Fault.FaultString
		}
		faultMsg := fmt.Sprintf("CWMP %s: %s", cwmpCode, cwmpMsg)
		session.mu.Lock()
		hadWANProvision := session.wanProvision != nil
		if session.summonPhase != 0 {
			session.summonPhase = 0
			session.summonMode = ""
			session.summonAllNames = nil
			session.summonAllParams = nil
			session.summonTargetPaths = nil
		}
		session.wanProvision = nil
		session.addObjFollowUp = nil
		session.mu.Unlock()
		h.log.WithField("session", sessionID).
			WithField("cwmp_code", cwmpCode).
			WithField("cwmp_msg", cwmpMsg).
			WithField("cleared_wan_provision", hadWANProvision).
			Warn("CWMP: CPE returned fault")
		h.handleTaskResponse(ctx, w, session, nil, faultMsg)

	default:
		h.log.WithField("session", sessionID).
			Warn("CWMP: Unrecognised message body; closing session")
		w.WriteHeader(http.StatusNoContent)
	}
}

func (h *Handler) mapperFor(name string, instances datamodel.InstanceMap) datamodel.Mapper {
	if m := schema.NewSchemaMapper(h.schemaRegistry, name, instances); m != nil {
		return m
	}
	model := datamodel.TR098
	if strings.HasSuffix(name, "tr181") {
		model = datamodel.TR181
	}
	return datamodel.ApplyInstanceMap(datamodel.NewMapper(model), instances)
}

// handleInform upserts the device and prepares discovery and tasks for the next POST.
func (h *Handler) handleInform(ctx context.Context, w http.ResponseWriter, _ *http.Request, env *Envelope, session *Session) {
	id := responseID(env)
	upsertReq := h.extractInformParams(env)

	session.mu.Lock()
	session.DeviceSerial = upsertReq.Serial
	session.mu.Unlock()
	if h.adoptInFlightBySerial(upsertReq.Serial, session) {
		h.log.
			WithField("session", session.ID).
			WithField("serial", upsertReq.Serial).
			Info("CWMP: adopted in-flight session state by serial")
	}
	h.sessionMgr.BindSerial(upsertReq.Serial, session)

	// Resolve the schema name before upsert so it is persisted to MongoDB.
	upsertReq.Schema = h.schemaResolver.Resolve(upsertReq.Manufacturer, upsertReq.ProductClass, upsertReq.DataModel)

	h.log.
		WithField("session", session.ID).
		WithField("serial", upsertReq.Serial).
		WithField("manufacturer", upsertReq.Manufacturer).
		Info("CWMP: Inform received from CPE")

	dev, err := h.deviceSvc.UpsertFromInform(ctx, upsertReq)
	if err != nil {
		h.log.WithError(err).WithField("serial", upsertReq.Serial).Error("CWMP: Upsert device failed")
		h.writeSoapFault(w, id, "Server", "9002", "Internal error")
		return
	}

	h.log.WithField("serial", dev.Serial).
		WithField("id", dev.ID.Hex()).Debug("CWMP: Device upserted")

	modelType := upsertReq.DataModel

	// Resolve device driver for vendor-specific provisioning.
	var driver *schema.DeviceDriver
	if h.driverRegistry != nil {
		driver = h.driverRegistry.Resolve(
			upsertReq.Manufacturer,
			upsertReq.ProductClass,
			modelType,
		)
		if driver != nil {
			h.log.
				WithField("serial", upsertReq.Serial).
				WithField("driver", driver.ID).
				Info("CWMP: resolved device driver")
		}
	}

	// Use discovery hints from the resolved driver when available.
	discoveryHints := discoveryHintsFromDriver(driver)
	instanceMap := datamodel.DiscoverInstancesWithHints(upsertReq.Parameters, discoveryHints)

	schemaName := upsertReq.Schema

	h.log.
		WithField("serial", upsertReq.Serial).
		WithField("schema", schemaName).
		Debug("CWMP: resolved device schema")

	mapper := h.mapperFor(schemaName, instanceMap)

	// Fetch real pending tasks first so we can factor them into the summon decision.
	pendingTasks, err := h.taskQueue.DequeuePending(ctx, upsertReq.Serial)
	if err != nil {
		h.log.WithError(err).WithField("serial", upsertReq.Serial).Error("CWMP: Dequeue pending tasks failed")
	}

	// If a full summon was explicitly requested via the API, perform it now and
	// skip the targeted summon entirely.
	full, err := h.taskQueue.ConsumeSummon(ctx, upsertReq.Serial)
	if err != nil {
		h.log.WithError(err).Warn("CWMP: failed to check for full summon")
	}
	if full {
		session.mu.Lock()
		session.summonPhase = 1
		session.summonMode = ""
		session.summonSchemaName = schemaName
		session.mu.Unlock()
		h.log.WithField("serial", upsertReq.Serial).Info("CWMP: executing pending full summon (API-triggered)")
	} else {
		// Trigger a targeted UI refresh summon (instead of full summon) so we only
		// fetch subtrees used by the dashboard/detail views. This is throttled to at
		// most once every 2 minutes per device to avoid overwhelming devices.
		shouldSummon := true
		if lastSummon, ok := h.lastSummonTime.Load(upsertReq.Serial); ok {
			if time.Since(lastSummon.(time.Time)) < 2*time.Minute {
				shouldSummon = false
				h.log.WithField("serial", upsertReq.Serial).
					WithField("last_summon_ago", time.Since(lastSummon.(time.Time)).String()).
					Debug("CWMP: targeted summon throttled (within 2min)")
			}
		}
		if shouldSummon {
			paths := uiSummonPaths(schemaName, driver)
			h.log.WithField("serial", upsertReq.Serial).
				WithField("schema", schemaName).
				WithField("path_count", len(paths)).
				Debug("CWMP: evaluating targeted UI summon paths")
			if len(paths) > 0 {
				session.mu.Lock()
				session.summonPhase = 3
				session.summonMode = "ui_refresh"
				session.summonSchemaName = schemaName
				session.summonTargetPaths = paths
				session.mu.Unlock()
				h.lastSummonTime.Store(upsertReq.Serial, time.Now())
				h.log.WithField("serial", upsertReq.Serial).
					WithField("paths", paths).
					Info("CWMP: scheduling targeted UI summon")
			}
		} else {
			// Within throttle window: if a WiFi or WAN task is pending, do a targeted
			// summon that fetches only the relevant subtree (one GPV round-trip) so
			// that instanceMap is accurate before the task is dispatched.
			targetedPaths, targetedType := targetedSummonPaths(schemaName, pendingTasks)
			if len(targetedPaths) > 0 {
				session.mu.Lock()
				session.summonPhase = 3
				session.summonMode = "task_discovery"
				session.summonSchemaName = schemaName
				session.summonTargetPaths = targetedPaths
				session.mu.Unlock()
				h.log.WithField("serial", upsertReq.Serial).
					WithField("task_type", targetedType).
					WithField("paths", targetedPaths).
					Info("CWMP: scheduling targeted summon for task requiring instance discovery")
			}
		}

	}
	// On "8 DIAGNOSTICS COMPLETE", prepend synthetic result-collection tasks
	// so results are fetched before executing new configuration tasks.
	var synthTasks []*task.Task
	if hasDiagnosticsCompleteEvent(env.Body.Inform) {
		diagTasks, _ := h.taskQueue.FindExecutingDiagnostics(ctx, upsertReq.Serial)
		for _, dt := range diagTasks {
			paths := task.BuildDiagResultPaths(dt.Type, mapper)
			if len(paths) == 0 {
				continue
			}
			payload, _ := json.Marshal(task.GetDiagResultPayload{
				OriginalTaskID:   dt.ID,
				OriginalTaskType: dt.Type,
				Paths:            paths,
			})
			synthTasks = append(synthTasks, &task.Task{
				ID:      dt.ID + "_collect",
				Serial:  upsertReq.Serial,
				Type:    task.TypeGetDiagResult,
				Payload: json.RawMessage(payload),
				Status:  task.StatusPending,
			})
		}
	}

	allTasks := append(synthTasks, pendingTasks...)

	session.mu.Lock()
	session.pendingTasks = allTasks
	session.mapper = mapper
	session.instanceMap = instanceMap
	session.driver = driver
	session.State = StateProcessing
	session.mu.Unlock()

	respXML, err := BuildInformResponse(id)
	if err != nil {
		h.log.WithError(err).Error("CWMP: Build InformResponse failed")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeXML(w, respXML)
}

// handleTransferComplete processes the TransferComplete message, marking the related task done or failed.
func (h *Handler) handleTransferComplete(ctx context.Context, env *Envelope) ([]byte, error) {
	tc := env.Body.TransferComplete
	id := responseID(env)

	h.log.
		WithField("command_key", tc.CommandKey).
		WithField("fault_code", tc.FaultStruct.FaultCode).
		Info("CWMP: Transfer complete received")

	if tc.CommandKey != "" {
		t, err := h.taskQueue.GetByID(ctx, tc.CommandKey)
		if err == nil && t != nil {
			now := time.Now().UTC()
			t.CompletedAt = &now
			if tc.FaultStruct.FaultCode == 0 {
				t.Status = task.StatusDone
			} else {
				t.Status = task.StatusFailed
				t.Error = fmt.Sprintf("fault %d: %s", tc.FaultStruct.FaultCode, tc.FaultStruct.FaultString)
			}
			if uerr := h.taskQueue.UpdateStatus(ctx, t); uerr != nil {
				h.log.WithError(uerr).WithField("task_id", t.ID).Error("CWMP: Failed to update task after TransferComplete")
			}
		}
	}

	return BuildEnvelope(id, Body{TransferCompleteResponse: &TransferCompleteResponse{}})
}

// handleGetRPCMethods returns the list of supported RPC methods.
func (h *Handler) handleGetRPCMethods(_ context.Context, env *Envelope) ([]byte, error) {
	id := responseID(env)
	methods := []string{
		"GetRPCMethods", "SetParameterValues", "GetParameterValues",
		"GetParameterNames", "AddObject", "DeleteObject",
		"Download", "Reboot", "FactoryReset",
	}
	return BuildEnvelope(id, Body{
		GetRPCMethodsResponse: &GetRPCMethodsResponse{
			MethodList: MethodList{Methods: methods},
		},
	})
}

// handleSetParamValuesResponse handles SetParameterValuesResponse.
// For async diagnostic tasks the response only means "diagnostic started"
// we keep them executing until DIAGNOSTICS COMPLETE arrives in a later Inform.
func (h *Handler) handleSetParamValuesResponse(ctx context.Context, w http.ResponseWriter, session *Session) {
	// If a WANProvision state machine is running, advance it instead of
	// immediately completing the task.
	session.mu.Lock()
	wp := session.wanProvision
	session.mu.Unlock()

	if wp != nil {
		h.log.WithField("step", wp.stepIndex()).
			WithField("total", wp.totalSteps()).
			Info("CWMP: WAN provision SetParams response")
		nextXML, err := wp.onSetParams()
		if err != nil {
			h.log.WithError(err).Error("CWMP: WAN provision SetParams step failed")
			session.mu.Lock()
			session.wanProvision = nil
			session.mu.Unlock()
			h.handleTaskResponse(ctx, w, session, nil, err.Error())
			return
		}
		if nextXML != nil {
			// More steps to go — keep currentTask set and send next request.
			h.writeSessionXML(w, session, nextXML)
			return
		}
		// All steps done — clear provision state and mark task complete.
		session.mu.Lock()
		session.wanProvision = nil
		session.mu.Unlock()
		h.log.WithField("task_id", wp.t.ID).Info("CWMP: WAN provisioning complete")
		h.handleTaskResponse(ctx, w, session, nil, "")
		return
	}

	session.mu.Lock()
	t := session.currentTask
	session.mu.Unlock()

	if t != nil && task.IsDiagnosticAsync(t.Type) {
		// Diagnostic is running asynchronously on the CPE.
		// Clear currentTask so the slot is available, but leave the task's
		// Redis status as StatusExecuting.
		session.mu.Lock()
		session.currentTask = nil
		session.mu.Unlock()

		h.log.
			WithField("task_id", t.ID).
			WithField("type", string(t.Type)).
			Info("CWMP: Async diagnostic started on CPE")

		h.dispatchNextOrClose(ctx, w, session)
		return
	}

	h.handleTaskResponse(ctx, w, session, nil, "")
}

// sendGetParameterNamesSummon sends a GetParameterNames RPC to the CPE to
// begin the full parameter summon process.
func (h *Handler) sendGetParameterNamesSummon(w http.ResponseWriter, session *Session) {
	session.mu.Lock()
	session.summonPhase = 1
	serial := session.DeviceSerial
	mapper := session.mapper
	schemaName := session.summonSchemaName
	session.mu.Unlock()

	// Determine root path from data-model, not vendor name.
	// TR-098 devices use "InternetGatewayDevice."; TR-181 devices use "Device."
	// Priority: schema name (contains tr098/tr181) → mapper type → default Device.
	rootPath := "Device."

	// Check schema name first (most reliable).
	if schemaName != "" {
		lowerSchema := strings.ToLower(schemaName)
		if strings.Contains(lowerSchema, "tr098") {
			rootPath = "InternetGatewayDevice."
		} else if strings.Contains(lowerSchema, "tr181") {
			rootPath = "Device."
		}
	}

	// Fall back to mapper model type if schema didn't determine path
	if rootPath == "Device." {
		if sm, ok := mapper.(*schema.SchemaMapper); ok && sm.ModelType() == datamodel.TR098 {
			rootPath = "InternetGatewayDevice."
		}
	}

	h.log.WithField("serial", serial).
		WithField("schema", schemaName).
		WithField("path", rootPath).
		Info("CWMP: sending GetParameterNames for summon")

	id := uuid.NewString()
	env, err := BuildGetParameterNames(id, rootPath, false)
	if err != nil {
		h.log.WithError(err).WithField("serial", serial).Error("CWMP: build GetParameterNames failed")
		session.mu.Lock()
		session.summonPhase = 0
		session.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	h.writeSessionXML(w, session, env)
}

// sendTargetedSummon sends a single GetParameterValues for specific object
// path prefixes (e.g. "Device.WiFi." or "Device.IP.Interface."), fetching only
// the parameters needed for instance discovery before a WiFi or WAN task.
// This completes in one round-trip instead of the full 10-batch summon.
func (h *Handler) sendTargetedSummon(ctx context.Context, w http.ResponseWriter, session *Session) {
	session.mu.Lock()
	paths := session.summonTargetPaths
	mode := session.summonMode
	serial := session.DeviceSerial
	session.summonPhase = 4 // waiting targeted GetParameterValuesResponse
	session.mu.Unlock()

	h.log.WithField("serial", serial).
		WithField("mode", mode).
		WithField("paths", paths).
		Info("CWMP: sending targeted GetParameterValues for instance discovery")

	id := uuid.NewString()
	env, err := BuildGetParameterValues(id, paths)
	if err != nil {
		h.log.WithError(err).WithField("serial", serial).Error("CWMP: build targeted GetParameterValues failed")
		session.mu.Lock()
		session.summonPhase = 0
		session.mu.Unlock()
		h.dispatchNextOrClose(ctx, w, session)
		return
	}
	h.writeSessionXML(w, session, env)
}

// handleTargetedSummonResponse processes the GetParameterValuesResponse for a
// targeted summon (phase 4). It rebuilds the session mapper from the returned
// params WITHOUT touching stored parameters for task-only discovery, then dispatches the pending task.
func (h *Handler) handleTargetedSummonResponse(ctx context.Context, w http.ResponseWriter, session *Session, params map[string]string) {
	session.mu.Lock()
	serial := session.DeviceSerial
	drv := session.driver
	mode := session.summonMode
	schemaName := session.summonSchemaName
	session.summonPhase = 0
	session.summonMode = ""
	session.summonTargetPaths = nil
	session.mu.Unlock()

	discoveryHints := discoveryHintsFromDriver(drv)
	instanceMap := datamodel.DiscoverInstancesWithHints(params, discoveryHints)

	h.log.WithField("serial", serial).
		WithField("wifi_ssid_indices", instanceMap.WiFiSSIDIndices).
		WithField("wifi_ap_indices", instanceMap.WiFiAPIndices).
		WithField("ppp_iface", instanceMap.PPPIfaceIdx).
		WithField("wan_iface", instanceMap.WANIPIfaceIdx).
		WithField("vlan_term", instanceMap.WANVLANTermIdx).
		WithField("wan_dev", instanceMap.WANDeviceIdx).
		WithField("wan_conn_dev", instanceMap.WANConnDevIdx).
		WithField("wan_ppp_conn", instanceMap.WANPPPConnIdx).
		WithField("wan_current_vlan", instanceMap.WANCurrentVLAN).
		Info("CWMP: targeted summon DiscoverInstances result")

	newMapper := h.mapperFor(schemaName, instanceMap)

	session.mu.Lock()
	session.mapper = newMapper
	session.instanceMap = instanceMap
	session.mu.Unlock()

	if mode == "ui_refresh" {
		if err := h.deviceSvc.MergeParameters(ctx, serial, params); err != nil {
			h.log.WithError(err).WithField("serial", serial).Warn("CWMP: merge targeted UI params to MongoDB failed")
		}

		h.persistDeviceInfo(ctx, serial, params, newMapper, drv)
	}
	h.dispatchNextOrClose(ctx, w, session)
}

// summonBatchSizeDefault is the default number of parameter names sent per
// GetParameterValues RPC during a parameter summon. Keep this small for TR-181
// TP-Link devices that can disconnect on large batches.
const summonBatchSizeDefault = 500

// summonBatchSizeTR098 is used for TR-098 devices to reduce the number of
// summon round-trips. This helps devices with very short Inform intervals
// (e.g. 10s) complete full summons before the next Inform starts.
const summonBatchSizeTR098 = 5000

func summonBatchSizeForSchema(schemaName string) int {
	lower := strings.ToLower(schemaName)
	if strings.Contains(lower, "tr098") {
		return summonBatchSizeTR098
	}
	return summonBatchSizeDefault
}

// handleGetParameterNamesResponse collects all leaf parameter names from the
// CPE's response and starts the first batched GetParameterValues fetch.
func (h *Handler) handleGetParameterNamesResponse(
	ctx context.Context,
	w http.ResponseWriter,
	session *Session,
	resp *GetParameterNamesResponse,
) {
	session.mu.Lock()
	serial := session.DeviceSerial
	schemaName := session.summonSchemaName
	session.mu.Unlock()

	// Collect only leaf parameters (skip object paths ending in ".").
	var names []string
	for _, info := range resp.ParameterList.ParameterInfoStructs {
		if !strings.HasSuffix(info.Name, ".") {
			names = append(names, info.Name)
		}
	}

	batchSize := summonBatchSizeForSchema(schemaName)
	nBatches := (len(names) + batchSize - 1) / batchSize
	h.log.WithField("serial", serial).
		WithField("total", len(names)).
		WithField("batch_size", batchSize).
		WithField("batches", nBatches).
		Info("CWMP: GetParameterNames received, starting batched fetch")

	if len(names) == 0 {
		session.mu.Lock()
		session.summonPhase = 0
		session.mu.Unlock()
		h.dispatchNextOrClose(ctx, w, session)
		return
	}

	session.mu.Lock()
	session.summonPhase = 2
	session.summonAllNames = names
	session.summonBatchIdx = 0
	session.summonAllParams = make(map[string]string, len(names))
	session.mu.Unlock()

	h.sendNextSummonBatch(ctx, w, session)
}

// sendNextSummonBatch sends the next GetParameterValues batch during a summon.
func (h *Handler) sendNextSummonBatch(ctx context.Context, w http.ResponseWriter, session *Session) {
	session.mu.Lock()
	names := session.summonAllNames
	idx := session.summonBatchIdx
	serial := session.DeviceSerial
	schemaName := session.summonSchemaName
	session.mu.Unlock()

	batchSize := summonBatchSizeForSchema(schemaName)
	start := idx * batchSize
	if start >= len(names) {
		// All batches done — save and finish.
		h.finishSummon(ctx, w, session)
		return
	}
	end := start + batchSize
	if end > len(names) {
		end = len(names)
	}
	batch := names[start:end]

	h.log.WithField("serial", serial).
		WithField("batch", idx+1).
		WithField("of", (len(names)+batchSize-1)/batchSize).
		WithField("params", len(batch)).
		Info("CWMP: fetching parameter batch")

	id := uuid.NewString()
	env, err := BuildGetParameterValues(id, batch)
	if err != nil {
		h.log.WithError(err).WithField("serial", serial).Error("CWMP: build GetParameterValues batch failed")
		session.mu.Lock()
		session.summonPhase = 0
		session.mu.Unlock()
		h.dispatchNextOrClose(ctx, w, session)
		return
	}
	h.writeSessionXML(w, session, env)
}

// finishSummon saves all accumulated parameters to MongoDB and rebuilds the mapper.
func (h *Handler) finishSummon(ctx context.Context, w http.ResponseWriter, session *Session) {
	session.mu.Lock()
	serial := session.DeviceSerial
	params := session.summonAllParams
	schemaName := session.summonSchemaName
	session.summonPhase = 0
	session.summonAllNames = nil
	session.summonAllParams = nil
	session.mu.Unlock()

	if len(params) == 0 {
		h.dispatchNextOrClose(ctx, w, session)
		return
	}
	if err := h.deviceSvc.UpdateParameters(ctx, serial, params); err != nil {
		h.log.WithError(err).WithField("serial", serial).Error("CWMP: save summoned parameters failed")
	} else {
		h.log.WithField("serial", serial).WithField("count", len(params)).Info("CWMP: full parameter summon complete")
	}

	session.mu.Lock()
	drv := session.driver
	session.mu.Unlock()
	discoveryHints := discoveryHintsFromDriver(drv)
	instanceMap := datamodel.DiscoverInstancesWithHints(params, discoveryHints)
	h.log.WithField("serial", serial).
		WithField("wan_iface", instanceMap.WANIPIfaceIdx).
		WithField("lan_iface", instanceMap.LANIPIfaceIdx).
		WithField("ppp_iface", instanceMap.PPPIfaceIdx).
		WithField("free_gpon", instanceMap.FreeGPONLinkIdx).
		Info("CWMP: summon DiscoverInstances result")
	newMapper := h.mapperFor(schemaName, instanceMap)
	session.mu.Lock()
	session.mapper = newMapper
	session.instanceMap = instanceMap
	session.mu.Unlock()

	h.persistDeviceInfo(ctx, serial, params, newMapper, drv)
	h.dispatchNextOrClose(ctx, w, session)
}

// Both targeted and full reads update the same device summary.
func (h *Handler) persistDeviceInfo(ctx context.Context, serial string, params map[string]string, newMapper datamodel.Mapper, drv *schema.DeviceDriver) {
	wifi24 := extractWiFiInfo(0, params, newMapper)
	wifi5 := extractWiFiInfo(1, params, newMapper)
	bandSteeringStatus := extractBandSteeringStatus(params, newMapper)
	wifi24.BandSteeringEnabled = bandSteeringStatus
	wifi5.BandSteeringEnabled = bandSteeringStatus
	lanInfo := extractLANInfo(params, newMapper)
	wansInfo := extractWANInfos(params, newMapper, drv)
	hosts := parseConnectedHosts(params, newMapper, drv)
	stats, _ := parseCPEStats(params, newMapper)

	var bestWanIP string
	for _, w := range wansInfo {
		if w.IPAddress != "" {
			bestWanIP = w.IPAddress
			break
		}
	}

	acsURL := params["Device.ManagementServer.URL"]
	if acsURL == "" {
		acsURL = params["InternetGatewayDevice.ManagementServer.URL"]
	}
	cpuUsage := extractCPUUsage(params, drv)
	patchRAMFromPct(drv, params, stats)
	devInfo := newMapper.ExtractDeviceInfo(params)

	infoUpdate := device.InfoUpdate{
		WANs:          wansInfo,
		UptimeSeconds: &stats.UptimeSeconds,
		RAMTotal:      &stats.RAMTotalKB,
		RAMFree:       &stats.RAMFreeKB,
		CPUUsage:      cpuUsage,
		ACSURL:        &acsURL,
		ModelName:     &devInfo.ModelName,
		SWVersion:     &devInfo.SWVersion,
		HWVersion:     &devInfo.HWVersion,
	}
	if lanInfo.IPAddress != "" {
		infoUpdate.IPAddress = &lanInfo.IPAddress
	}
	if bestWanIP != "" {
		infoUpdate.WANIP = &bestWanIP
	}
	if wifi24.SSID != "" || wifi24.Enabled || wifi24.Channel > 0 {
		infoUpdate.WiFi24 = &wifi24
	}
	if wifi5.SSID != "" || wifi5.Enabled || wifi5.Channel > 0 {
		infoUpdate.WiFi5 = &wifi5
	}
	if lanInfo.IPAddress != "" || lanInfo.DHCPEnabled {
		infoUpdate.LAN = &lanInfo
	}
	infoUpdate.ConnectedHosts = hosts
	if acsURL == "" {
		infoUpdate.ACSURL = nil
	}
	if stats.RAMTotalKB == 0 {
		infoUpdate.RAMTotal = nil
		infoUpdate.RAMFree = nil
	}
	if stats.UptimeSeconds == 0 {
		infoUpdate.UptimeSeconds = nil
	}
	if err := h.deviceSvc.UpdateInfo(ctx, serial, infoUpdate); err != nil {
		h.log.WithError(err).WithField("serial", serial).Warn("CWMP: persist device summary failed")
	}
}

func isCredentialPath(path string) bool {
	key := strings.ToLower(path)
	return strings.HasSuffix(key, "password") || strings.HasSuffix(key, "passphrase") || strings.HasSuffix(key, "presharedkey") || strings.HasSuffix(key, "wepkey")
}

// handleGetParamValuesResponse routes the parsed parameter map to the correct
// result handler depending on the current task type.
func (h *Handler) handleGetParamValuesResponse(
	ctx context.Context,
	w http.ResponseWriter,
	session *Session,
	resp *GetParameterValuesResponse,
) {
	params := buildGetParamResult(resp)

	// Handle summon phase 2: accumulate batch results, send next or finish.
	session.mu.Lock()
	summonPhase := session.summonPhase
	session.mu.Unlock()

	if summonPhase == 2 || summonPhase == 4 {
		// Some CPEs return cleartext credentials during subtree discovery.
		for path := range params {
			if isCredentialPath(path) {
				delete(params, path)
			}
		}
	}
	if summonPhase == 2 {
		// Accumulate results from this batch.
		session.mu.Lock()
		for k, v := range params {
			session.summonAllParams[k] = v
		}
		session.summonBatchIdx++
		session.mu.Unlock()
		// Send next batch or finish if all done.
		h.sendNextSummonBatch(ctx, w, session)
		return
	}
	if summonPhase == 4 {
		h.handleTargetedSummonResponse(ctx, w, session, params)
		return
	}

	session.mu.Lock()
	t := session.currentTask
	session.currentTask = nil
	mapper := session.mapper
	drv := session.driver
	session.mu.Unlock()

	if t == nil {
		h.dispatchNextOrClose(ctx, w, session)
		return
	}

	switch t.Type {

	case task.TypeGetDiagResult:
		// Synthetic collect task resolve original diagnostic task.
		var p task.GetDiagResultPayload
		if err := json.Unmarshal(t.Payload, &p); err != nil {
			h.log.WithError(err).WithField("task_id", t.ID).Error("CWMP: Unmarshal GetDiagResultPayload")
			break
		}
		origTask, err := h.taskQueue.GetByID(ctx, p.OriginalTaskID)
		if err != nil || origTask == nil {
			h.log.WithError(err).WithField("orig_id", p.OriginalTaskID).Error("CWMP: Original diag task not found")
			break
		}
		result := parseDiagResult(p.OriginalTaskType, params, mapper, origTask)
		now := time.Now().UTC()
		origTask.CompletedAt = &now
		origTask.Status = task.StatusDone
		origTask.Result = result
		if uerr := h.taskQueue.UpdateStatus(ctx, origTask); uerr != nil {
			h.log.WithError(uerr).WithField("task_id", origTask.ID).Error("CWMP: Update diag task status")
		}
		// Persist result into device info where applicable.
		h.persistDiagToDevice(ctx, origTask.Serial, p.OriginalTaskType, result, params, mapper)

	case task.TypeConnectedDevices:
		hosts := parseConnectedHosts(params, mapper, drv)
		now := time.Now().UTC()
		t.CompletedAt = &now
		t.Status = task.StatusDone
		t.Result = hosts
		_ = h.taskQueue.UpdateStatus(ctx, t)
		_ = h.deviceSvc.UpdateInfo(ctx, t.Serial, device.InfoUpdate{ConnectedHosts: hosts})

	case task.TypeCPEStats:
		statsResult, wanPartial := parseCPEStats(params, mapper)
		now := time.Now().UTC()
		t.CompletedAt = &now
		t.Status = task.StatusDone
		t.Result = statsResult
		_ = h.taskQueue.UpdateStatus(ctx, t)
		_ = h.deviceSvc.UpdateInfo(ctx, t.Serial, device.InfoUpdate{WANs: []device.WANInfo{wanPartial}})

	case task.TypePortForwarding:
		rules := parsePortMappingRules(params, mapper)
		now := time.Now().UTC()
		t.CompletedAt = &now
		t.Status = task.StatusDone
		t.Result = rules
		_ = h.taskQueue.UpdateStatus(ctx, t)

	default:
		// Generic GetParams  store raw map.
		h.completeTask(ctx, t, params, "")
	}

	h.dispatchNextOrClose(ctx, w, session)
}

// handleDownloadResponse handles the CPE's immediate reply to a Download RPC.
func (h *Handler) handleDownloadResponse(ctx context.Context, w http.ResponseWriter, session *Session, resp *DownloadResponse) {
	if resp.Status == 0 {
		h.handleTaskResponse(ctx, w, session, nil, "")
		return
	}
	// Status=1: async download; keep currentTask alive for TransferComplete.
	session.mu.Lock()
	var next *task.Task
	if len(session.pendingTasks) > 0 {
		next = session.pendingTasks[0]
		session.pendingTasks = session.pendingTasks[1:]
	}
	session.mu.Unlock()

	if next != nil {
		h.dispatchTask(ctx, w, session, next)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAddObjectResponse receives the new instance number and sends the
// follow-up SetParameterValues to configure the newly created object.
func (h *Handler) handleAddObjectResponse(ctx context.Context, w http.ResponseWriter, session *Session, resp *AddObjectResponse) {
	// WANProvision takes priority over the legacy addObjFollowUp hook.
	session.mu.Lock()
	wp := session.wanProvision
	fn := session.addObjFollowUp
	session.addObjFollowUp = nil
	session.mu.Unlock()

	if wp != nil {
		h.log.WithField("step", wp.stepIndex()).
			WithField("total", wp.totalSteps()).
			WithField("instance", resp.InstanceNumber).
			Info("CWMP: WAN provision AddObject response")
		nextXML, err := wp.onAddObject(resp.InstanceNumber)
		if err != nil {
			h.log.WithError(err).Error("CWMP: WAN provision AddObject step failed")
			session.mu.Lock()
			session.wanProvision = nil
			session.mu.Unlock()
			h.handleTaskResponse(ctx, w, session, nil, err.Error())
			return
		}
		if nextXML != nil {
			h.writeSessionXML(w, session, nextXML)
			return
		}
		// All steps complete.
		session.mu.Lock()
		session.wanProvision = nil
		session.mu.Unlock()
		h.log.WithField("task_id", wp.t.ID).Info("CWMP: WAN provisioning complete")
		h.handleTaskResponse(ctx, w, session, nil, "")
		return
	}

	if fn == nil {
		h.handleTaskResponse(ctx, w, session, nil, "")
		return
	}

	taskXML, err := fn(resp.InstanceNumber)
	if err != nil {
		h.log.WithError(err).WithField("instance", resp.InstanceNumber).Error("CWMP: build port-mapping SetParameterValues")
		h.handleTaskResponse(ctx, w, session, nil, err.Error())
		return
	}
	h.writeSessionXML(w, session, taskXML)
}

// handleDeleteObjectResponse handles DeleteObjectResponse.
// If a WANProvision delete flow is running, advances the state machine.
func (h *Handler) handleDeleteObjectResponse(ctx context.Context, w http.ResponseWriter, session *Session) {
	session.mu.Lock()
	wp := session.wanProvision
	session.mu.Unlock()

	if wp != nil {
		h.log.WithField("step", wp.stepIndex()).
			WithField("total", wp.totalSteps()).
			Info("CWMP: WAN provision DeleteObject response")
		nextXML, err := wp.onDeleteObject()
		if err != nil {
			h.log.WithError(err).Error("CWMP: WAN provision Delete step failed")
			session.mu.Lock()
			session.wanProvision = nil
			session.mu.Unlock()
			h.handleTaskResponse(ctx, w, session, nil, err.Error())
			return
		}
		if nextXML != nil {
			h.writeSessionXML(w, session, nextXML)
			return
		}
		// All steps complete.
		session.mu.Lock()
		session.wanProvision = nil
		session.mu.Unlock()
		h.log.WithField("task_id", wp.t.ID).Info("CWMP: WAN provisioning (delete+add) complete")
		h.handleTaskResponse(ctx, w, session, nil, "")
		return
	}

	// No provision running — simple delete task completed.
	h.handleTaskResponse(ctx, w, session, nil, "")
}

// handleTaskResponse marks the current in-flight task done or failed and
// dispatches the next pending task.
func (h *Handler) handleTaskResponse(ctx context.Context, w http.ResponseWriter, session *Session, result any, errMsg string) {
	session.mu.Lock()
	t := session.currentTask
	session.currentTask = nil
	serial := session.DeviceSerial
	session.mu.Unlock()

	if t != nil {
		// After a successful WAN/WiFi/LAN task, force a fresh summon on the next
		// Inform so UI sections (Network / WiFi) are updated immediately with the
		// latest interface state instead of waiting for summon throttle timeout.
		if (t.Type == task.TypeWAN || t.Type == task.TypeWifi || t.Type == task.TypeLAN) && errMsg == "" {
			h.lastSummonTime.Delete(serial)
		}
		h.completeTask(ctx, t, result, errMsg)
	}

	h.dispatchNextOrClose(ctx, w, session)
}

// dispatchTask marks t as executing, builds its CWMP XML, and writes it to w.
func (h *Handler) dispatchTask(ctx context.Context, w http.ResponseWriter, session *Session, t *task.Task) {
	// Synthetic tasks (TypeGetDiagResult) are never written to Redis.
	if t.Type != task.TypeGetDiagResult {
		now := time.Now().UTC()
		t.Status = task.StatusExecuting
		t.ExecutedAt = &now
		t.Attempts++
		if err := h.taskQueue.UpdateStatus(ctx, t); err != nil {
			h.log.WithError(err).WithField("task_id", t.ID).Error("CWMP: Mark task executing failed")
			h.dispatchNextOrClose(ctx, w, session)
			return
		}
	}

	session.mu.Lock()
	mapper := session.mapper
	session.mu.Unlock()

	taskXML, buildErr := h.executeTask(ctx, t, mapper, session, w)
	if buildErr != nil {
		session.mu.Lock()
		session.currentTask = nil
		session.wanProvision = nil
		session.addObjFollowUp = nil
		session.mu.Unlock()
		now2 := time.Now().UTC()
		if t.Type != task.TypeGetDiagResult {
			t.Status = task.StatusFailed
			t.CompletedAt = &now2
			t.Error = buildErr.Error()
			if uerr := h.taskQueue.UpdateStatus(ctx, t); uerr != nil {
				h.log.WithError(uerr).WithField("task_id", t.ID).Error("CWMP: Update failed task status")
			}
		}
		h.log.WithError(buildErr).WithField("task_id", t.ID).Error("CWMP: execute task failed")
		h.dispatchNextOrClose(ctx, w, session)
		return
	}

	if taskXML == nil {
		// executeTask handled the response itself (e.g. AddObject sets up follow-up).
		return
	}

	session.mu.Lock()
	session.currentTask = t
	session.mu.Unlock()

	h.log.
		WithField("task_id", t.ID).
		WithField("type", string(t.Type)).
		Info("CWMP: dispatching task to CPE")

	h.writeSessionXML(w, session, taskXML)
}

// executeTask converts a Task into CWMP XML bytes.
// For port-forwarding add it also configures session.addObjFollowUp and returns nil.
func (h *Handler) executeTask(ctx context.Context, t *task.Task, mapper datamodel.Mapper, session *Session, w http.ResponseWriter) ([]byte, error) {

	exe := task.NewExecutor()
	switch t.Type {

	// WAN task: full PPPoE provisioning or credential-only update.
	case task.TypeWAN:
		var p task.WANPayload
		if err := json.Unmarshal(t.Payload, &p); err != nil {
			return nil, fmt.Errorf("unmarshal wan payload: %w", err)
		}

		session.mu.Lock()
		im := session.instanceMap
		session.mu.Unlock()
		wanDevIdx := im.WANDeviceIdx
		if wanDevIdx == 0 {
			wanDevIdx = 1
		}
		wanConnIdx := im.WANConnDevIdx
		if wanConnIdx == 0 {
			wanConnIdx = 1
		}
		wanIPConnIdx := im.WANIPConnIdx
		if wanIPConnIdx == 0 {
			wanIPConnIdx = 1
		}
		wanPPPConnIdx := im.WANPPPConnIdx
		if wanPPPConnIdx == 0 {
			wanPPPConnIdx = 1
		}

		connType := strings.TrimSpace(strings.ToLower(p.ConnectionType))
		isPPPoE := connType == "pppoe"
		if !isPPPoE && connType == "" {
			// Some API callers omit connection_type for PPPoE updates/provisioning.
			// Infer PPPoE intent when PPP credentials or VLAN are supplied.
			isPPPoE = p.Username != "" || p.Password != "" || p.VLAN > 0
		}

		// isTR098PPPoEProvisioned returns true when the device is TR-098 and
		// already has a WANPPPConnection object (C-DATA/ZTE pre-provisioned WANs).
		isTR098PPPoEProvisioned := im.WANPPPConnIdx > 0
		// isTR181PPPoEProvisioned returns true when the device is TR-181 and
		// already has both a WAN IP interface and a PPP interface.
		isTR181PPPoEProvisioned := im.WANIPIfaceIdx > 0 && im.PPPIfaceIdx > 0

		if isPPPoE && !isTR098PPPoEProvisioned && !isTR181PPPoEProvisioned {
			// Missing WAN/PPP runtime interface: device needs full PPPoE provisioning.
			// This commonly happens after WAN is deleted from the ONT web UI: WAN IP
			// objects may still exist, but PPP interface is gone. In that case we must
			// not fall back to generic SetParameterValues (it can push invalid
			// X_TP_ConnType/PPP paths and trigger 9003 faults).
			session.mu.Lock()
			drv := session.driver
			session.mu.Unlock()
			if p.VLAN == 0 && (mapper.WANProvisioningType() == "add_object" || (drv != nil && drv.GetProvisionFlow("wan_pppoe_new") != nil)) {
				return nil, fmt.Errorf("WAN full provisioning requires VLAN ID")
			}
			if p.Username == "" {
				return nil, fmt.Errorf("WAN full provisioning requires PPPoE username")
			}

			var wp *WANProvision
			if drv != nil && drv.GetProvisionFlow("wan_pppoe_new") != nil {
				// Use YAML-driven provisioning flow from device driver.
				var err error
				mtuVal := "1492"
				if p.MTU > 0 {
					mtuVal = strconv.Itoa(p.MTU)
				} else if v := drv.Config["default_mtu"]; v != "" {
					mtuVal = v
				}
				newVars := map[string]string{
					"vlan_id":      strconv.Itoa(p.VLAN),
					"username":     p.Username,
					"password":     p.Password,
					"gpon_idx":     strconv.Itoa(im.FreeGPONLinkIdx),
					"wan_dev":      strconv.Itoa(wanDevIdx),
					"wan_conn":     strconv.Itoa(wanConnIdx),
					"wan_ip_conn":  strconv.Itoa(wanIPConnIdx),
					"wan_ppp_conn": strconv.Itoa(wanPPPConnIdx),
					"ipv6_enabled": wanIPv6EnabledStr(p),
					"mtu":          mtuVal,
				}
				if v := resolveWANIPMode(p, drv); v != "" {
					newVars["wan_ip_mode"] = v
				}
				wp, err = newWANProvisionFromDriver(t, drv, "wan_pppoe_new", newVars)
				if err != nil {
					return nil, fmt.Errorf("create driver provision flow: %w", err)
				}
				h.log.WithField("task_id", t.ID).
					WithField("driver", drv.ID).
					WithField("flow", "wan_pppoe_new").
					WithField("gpon_idx", im.FreeGPONLinkIdx).
					WithField("vlan", p.VLAN).
					Info("CWMP: starting driver-based WAN PPPoE provisioning")
			} else if mapper.WANProvisioningType() == "add_object" {
				// Legacy add_object fallback (no driver loaded).
				wp = newWANProvision(t, im.FreeGPONLinkIdx, p.VLAN, p.Username, p.Password)
				h.log.WithField("task_id", t.ID).
					WithField("gpon_idx", im.FreeGPONLinkIdx).
					WithField("vlan", p.VLAN).
					Info("CWMP: starting legacy WAN PPPoE provisioning (add_object)")
			}

			if wp != nil {
				session.mu.Lock()
				session.wanProvision = wp
				session.currentTask = t
				session.mu.Unlock()
				xmlBytes, err := wp.buildCurrentXML()
				if err != nil {
					return nil, err
				}
				h.writeSessionXML(w, session, xmlBytes)
				return nil, nil // response already written
			}

			// Generic devices (set_params): single SetParameterValues.
			genParams, err := buildGenericWANParams(p, im, mapper)
			if err != nil {
				return nil, err
			}
			h.log.WithField("task_id", t.ID).
				WithField("provisioning_type", mapper.WANProvisioningType()).
				Info("CWMP: starting generic PPPoE provisioning (set_params)")
			return BuildSetParameterValues(t.ID, genParams)
		}

		if isPPPoE && (isTR181PPPoEProvisioned || isTR098PPPoEProvisioned) {
			// PPPoE already provisioned: update credentials and/or VLAN

			// Determine update mode based on whether VLAN is changing
			vlanChanging := p.VLAN > 0 && p.VLAN != im.WANCurrentVLAN
			credentialsChanging := p.Username != "" || p.Password != ""

			if vlanChanging {
				if p.Username == "" {
					return nil, fmt.Errorf("WAN PPPoE VLAN change requires PPPoE username")
				}
			}

			if !vlanChanging && !credentialsChanging {
				return nil, fmt.Errorf("WAN update: no credentials or VLAN change provided")
			}

			session.mu.Lock()
			drv := session.driver
			session.mu.Unlock()

			if drv != nil {
				// Choose the correct update flow.
				// Both flows are single-step YAML (single SetParameterValues RPC) so
				// an Inform arriving mid-flow cannot leave the device in a broken state.
				// BuildSetParameterValues sorts: Enable=0 → VLANID → credentials → Enable=1.
				flowName := "wan_pppoe_update"
				inputVars := map[string]string{
					"ip_iface_idx":  strconv.Itoa(im.WANIPIfaceIdx),
					"ppp_iface_idx": strconv.Itoa(im.PPPIfaceIdx),
					"username":      p.Username,
					"password":      p.Password,
					"wan_dev":       strconv.Itoa(wanDevIdx),
					"wan_conn":      strconv.Itoa(wanConnIdx),
					"wan_ip_conn":   strconv.Itoa(wanIPConnIdx),
					"wan_ppp_conn":  strconv.Itoa(wanPPPConnIdx),
					"ipv6_enabled":  wanIPv6EnabledStr(p),
				}
				if p.IPv6Enabled == nil {
					// Preserve the current IP mode on credential-only updates.
					inputVars["ipv6_enabled"] = ""
					inputVars["wan_ip_mode"] = ""
				} else if v := resolveWANIPMode(p, drv); v != "" {
					inputVars["wan_ip_mode"] = v
				}

				if vlanChanging {
					// For TR-181, VLAN change requires a VLANTermination index.
					// For TR-098 (C-DATA), VLAN is embedded in WANPPPConnection via
					// X_CT-COM_VLANIDMark — no separate WANVLANTermination exists.
					if isTR181PPPoEProvisioned && (im.WANIPIfaceIdx == 0 || im.PPPIfaceIdx == 0 || im.WANVLANTermIdx == 0) {
						return nil, fmt.Errorf("WAN PPPoE VLAN change requires instance map (ip=%d ppp=%d vlan=%d)",
							im.WANIPIfaceIdx, im.PPPIfaceIdx, im.WANVLANTermIdx)
					}
					flowName = "wan_pppoe_update_vlan"
					inputVars["vlan_id"] = strconv.Itoa(p.VLAN)
					inputVars["vlan_term_idx"] = strconv.Itoa(im.WANVLANTermIdx)
				}

				wp, err := newWANProvisionFromDriver(t, drv, flowName, inputVars)
				if err != nil {
					return nil, fmt.Errorf("create driver WAN update flow %q: %w", flowName, err)
				}

				h.log.WithField("task_id", t.ID).
					WithField("driver", drv.ID).
					WithField("flow", flowName).
					WithField("ppp_idx", im.PPPIfaceIdx).
					WithField("ip_idx", im.WANIPIfaceIdx).
					WithField("old_vlan", im.WANCurrentVLAN).
					WithField("new_vlan", p.VLAN).
					WithField("vlan_change", vlanChanging).
					Info("CWMP: WAN PPPoE update via driver YAML flow (atomic single-step)")

				session.mu.Lock()
				session.wanProvision = wp
				session.currentTask = t
				session.mu.Unlock()

				xmlBytes, err := wp.buildCurrentXML()
				if err != nil {
					return nil, err
				}
				h.writeSessionXML(w, session, xmlBytes)
				return nil, nil
			}

			// Fallback: no driver loaded — build params directly using mapper paths.
			// This path is only hit for devices without a YAML driver registered.
			params := make(map[string]string)
			h.log.WithField("task_id", t.ID).
				WithField("vlan_change", vlanChanging).
				Info("CWMP: WAN PPPoE update fallback (no driver, set_params)")

			if p.Username != "" {
				params[mapper.WANPPPoEUserPath()] = p.Username
			}
			if p.Password != "" {
				params[mapper.WANPPPoEPassPath()] = p.Password
			}
			if vlanChanging && im.WANVLANTermIdx > 0 {
				params[fmt.Sprintf("Device.Ethernet.VLANTermination.%d.VLANID", im.WANVLANTermIdx)] = strconv.Itoa(p.VLAN)
				params[fmt.Sprintf("Device.IP.Interface.%d.Enable", im.WANIPIfaceIdx)] = "0"
			}
			if im.PPPIfaceIdx > 0 {
				params[fmt.Sprintf("Device.PPP.Interface.%d.AuthenticationProtocol", im.PPPIfaceIdx)] = "AUTO_AUTH"
				params[fmt.Sprintf("Device.PPP.Interface.%d.Enable", im.PPPIfaceIdx)] = "1"
			}
			if im.WANIPIfaceIdx > 0 {
				params[fmt.Sprintf("Device.IP.Interface.%d.Enable", im.WANIPIfaceIdx)] = "1"
			}
			if len(params) == 0 {
				return nil, fmt.Errorf("WAN update fallback: no parameters could be built")
			}

			return BuildSetParameterValues(t.ID, params)
		}

		// Non-PPPoE WAN task: use the generic executor.
		params, err := exe.BuildSetParams(ctx, t, mapper)
		if err != nil {
			return nil, err
		}
		if len(params) == 0 {
			return nil, fmt.Errorf("task %s produced no parameters", t.ID)
		}
		return BuildSetParameterValues(t.ID, params)

	// WiFi task: YAML-driven via device driver flow.
	case task.TypeWifi:
		var wifiPayload task.WiFiPayload
		if err := json.Unmarshal(t.Payload, &wifiPayload); err != nil {
			return nil, fmt.Errorf("unmarshal wifi payload: %w", err)
		}

		session.mu.Lock()
		drv := session.driver
		session.mu.Unlock()

		if drv == nil || drv.GetProvisionFlow("wifi_update") == nil {
			params, err := exe.BuildSetParams(ctx, t, mapper)
			if err != nil {
				return nil, err
			}
			return BuildSetParameterValues(t.ID, params)
		}
		params, err := buildWiFiParamsFromDriverFlow(t, drv, mapper, wifiPayload)
		if err != nil {
			return nil, err
		}
		if len(params) == 0 {
			return nil, fmt.Errorf("task %s produced no parameters", t.ID)
		}

		h.log.WithField("task_id", t.ID).
			WithField("driver", drv.ID).
			WithField("flow", "wifi_update").
			Info("CWMP: WiFi update via driver YAML flow")

		return BuildSetParameterValues(t.ID, params)

	// SetParameterValues-based tasks
	case task.TypeLAN, task.TypeSetParams,
		task.TypePingTest, task.TypeTraceroute, task.TypeSpeedTest:
		params, err := exe.BuildSetParams(ctx, t, mapper)
		if err != nil {
			return nil, err
		}
		if len(params) == 0 {
			return nil, fmt.Errorf("task %s produced no parameters", t.ID)
		}
		return BuildSetParameterValues(t.ID, params)

	// Legacy diagnostic
	case task.TypeDiagnostic:
		var p task.DiagnosticPayload
		if err := json.Unmarshal(t.Payload, &p); err != nil {
			return nil, fmt.Errorf("unmarshal diagnostic payload: %w", err)
		}
		params, _ := exe.BuildSetParams(ctx, t, mapper)
		if len(params) == 0 {
			params = map[string]string{diagnosticStatePath(p.DiagType, mapper): "Requested"}
		}
		return BuildSetParameterValues(t.ID, params)

	// GetParameterValues-based tasks
	case task.TypeGetParams, task.TypeConnectedDevices, task.TypeCPEStats:
		names, err := exe.BuildGetParams(ctx, t, mapper)
		if err != nil {
			return nil, err
		}
		if len(names) == 0 {
			return nil, fmt.Errorf("task %s has no parameter names", t.ID)
		}
		return BuildGetParameterValues(t.ID, names)

	// Synthetic diagnostic result collection
	case task.TypeGetDiagResult:
		var p task.GetDiagResultPayload
		if err := json.Unmarshal(t.Payload, &p); err != nil {
			return nil, fmt.Errorf("unmarshal GetDiagResultPayload: %w", err)
		}
		if len(p.Paths) == 0 {
			return nil, fmt.Errorf("GetDiagResult task %s has no paths", t.ID)
		}
		return BuildGetParameterValues(t.ID, p.Paths)

	// Port forwarding
	case task.TypePortForwarding:
		var p task.PortForwardingPayload
		if err := json.Unmarshal(t.Payload, &p); err != nil {
			return nil, fmt.Errorf("unmarshal port_forwarding payload: %w", err)
		}
		switch p.Action {
		case task.PortForwardingAdd:
			// Step 1: AddObject to create the new instance.
			// Step 2 (on AddObjectResponse): SetParameterValues to configure it.
			base := mapper.PortMappingBasePath()
			xml, err := BuildAddObject(t.ID, base)
			if err != nil {
				return nil, err
			}
			pCopy := p
			session.mu.Lock()
			session.currentTask = t
			session.addObjFollowUp = func(instanceNum int) ([]byte, error) {
				params := buildPortMappingParams(base, instanceNum, pCopy)
				return BuildSetParameterValues(t.ID, params)
			}
			session.mu.Unlock()
			h.writeSessionXML(w, session, xml)
			return nil, nil // signal: already wrote response

		case task.PortForwardingRemove:
			if p.InstanceNumber <= 0 {
				return nil, fmt.Errorf("port_forwarding remove requires instance_number")
			}
			objPath := fmt.Sprintf("%s%d.", mapper.PortMappingBasePath(), p.InstanceNumber)
			return BuildDeleteObject(t.ID, objPath)

		case task.PortForwardingList:
			names, _ := exe.BuildGetParams(ctx, t, mapper)
			if len(names) == 0 {
				return nil, fmt.Errorf("port_forwarding list produced no paths")
			}
			return BuildGetParameterValues(t.ID, names)

		default:
			return nil, fmt.Errorf("unknown port_forwarding action: %s", p.Action)
		}

	// Simple one-shot tasks
	case task.TypeReboot:

		return BuildReboot(t.ID, t.ID)

	case task.TypeFactoryReset:
		return BuildFactoryReset(t.ID)

	case task.TypeFirmware:
		var p task.FirmwarePayload
		if err := json.Unmarshal(t.Payload, &p); err != nil {
			return nil, err
		}
		ft := p.FileType
		if ft == "" {
			ft = "1 Firmware Upgrade Image"
		}
		return BuildDownload(t.ID, &Download{
			CommandKey: t.ID,
			FileType:   ft,
			URL:        p.URL,
			Username:   p.Username,
			Password:   p.Password,
		})

	default:
		return nil, fmt.Errorf("unknown task type: %s", t.Type)
	}
}

// dispatchNextOrClose pops the next pending task and dispatches it, or closes
// the session with HTTP 204 if the queue is empty.
func (h *Handler) dispatchNextOrClose(ctx context.Context, w http.ResponseWriter, session *Session) {
	session.mu.Lock()
	var next *task.Task
	if len(session.pendingTasks) > 0 {
		next = session.pendingTasks[0]
		session.pendingTasks = session.pendingTasks[1:]
	}
	session.mu.Unlock()

	if next != nil {
		h.dispatchTask(ctx, w, session, next)
		return
	}
	session.setState(StateDone)
	w.WriteHeader(http.StatusNoContent)
}

// completeTask marks a task done or failed and persists the update to Redis.
func (h *Handler) completeTask(ctx context.Context, t *task.Task, result any, errMsg string) {
	now := time.Now().UTC()
	t.CompletedAt = &now
	if errMsg != "" {
		t.Status = task.StatusFailed
		t.Error = errMsg
	} else {
		t.Status = task.StatusDone
		if result != nil {
			t.Result = result
		}
	}
	if uerr := h.taskQueue.UpdateStatus(ctx, t); uerr != nil {
		h.log.WithError(uerr).WithField("task_id", t.ID).Error("CWMP: Update completed task status")
		return
	}

	h.log.
		WithField("task_id", t.ID).
		WithField("status", string(t.Status)).
		Info("CWMP: task completed")
}

// parseDiagResult dispatches to the correct result parser based on task type.
func parseDiagResult(taskType task.Type, params map[string]string, mapper datamodel.Mapper, origTask *task.Task) any {
	switch taskType {
	case task.TypePingTest, task.TypeDiagnostic:
		return parsePingResult(params, mapper)
	case task.TypeTraceroute:
		return parseTracerouteResult(params, mapper)
	case task.TypeSpeedTest:
		var p task.SpeedTestPayload
		_ = json.Unmarshal(origTask.Payload, &p)
		return parseSpeedTestResult(params, mapper, p)
	}
	return params
}

// persistDiagToDevice stores diagnostic results back into the device document
// where applicable (e.g. connected hosts → device.connected_hosts).
func (h *Handler) persistDiagToDevice(
	ctx context.Context,
	serial string,
	taskType task.Type,
	result any,
	params map[string]string,
	mapper datamodel.Mapper,
) {
	switch taskType {
	case task.TypeConnectedDevices:
		if hosts, ok := result.([]device.ConnectedHost); ok {
			_ = h.deviceSvc.UpdateInfo(ctx, serial, device.InfoUpdate{ConnectedHosts: hosts})
		}
	case task.TypeCPEStats:
		_, wan := parseCPEStats(params, mapper)
		_ = h.deviceSvc.UpdateInfo(ctx, serial, device.InfoUpdate{WANs: []device.WANInfo{wan}})
	}
}

func (h *Handler) extractInformParams(env *Envelope) *device.UpsertRequest {
	inf := env.Body.Inform
	req := &device.UpsertRequest{
		Serial:       inf.DeviceId.SerialNumber,
		OUI:          inf.DeviceId.OUI,
		Manufacturer: inf.DeviceId.Manufacturer,
		ProductClass: inf.DeviceId.ProductClass,
		Parameters:   make(map[string]string, len(inf.ParameterList.ParameterValueStructs)),
	}

	for _, pv := range inf.ParameterList.ParameterValueStructs {
		name := pv.Name
		val := pv.Value.Data
		if isCredentialPath(name) {
			continue
		}
		req.Parameters[name] = val

		lower := strings.ToLower(name)
		switch {
		case strings.HasSuffix(lower, "modelname"):
			req.ModelName = val
		case strings.HasSuffix(lower, "softwareversion"):
			req.SWVersion = val
		case strings.HasSuffix(lower, "hardwareversion"):
			req.HWVersion = val
		case strings.HasSuffix(lower, "bootloaderversion"):
			req.BLVersion = val
		case strings.HasSuffix(lower, "externalipaddress") || strings.HasSuffix(lower, "wanipaddress"):
			req.WANIP = val
		case strings.HasSuffix(lower, "ipaddress") && req.IPAddress == "":
			req.IPAddress = val
		case strings.HasSuffix(lower, "uptime"):
			if v, err := parseInt64(val); err == nil {
				req.UptimeSeconds = v
			}
		case strings.HasSuffix(lower, "memorystatus.total"):
			if v, err := parseInt64(val); err == nil {
				req.RAMTotal = v
			}
		case strings.HasSuffix(lower, "memorystatus.free"):
			if v, err := parseInt64(val); err == nil {
				req.RAMFree = v
			}
		case strings.HasSuffix(lower, "managementserver.url") && req.ACSURL == "":
			req.ACSURL = val
		}
	}

	// Detect data model by scanning all Inform parameters in one pass.
	// InternetGatewayDevice.* (TR-098) takes priority over Device.* (TR-181)
	// because some CDATA/ZTE ONTs send both prefixes in a single Inform.
	hasIGD, hasDev := false, false
	for name := range req.Parameters {
		if strings.HasPrefix(name, "InternetGatewayDevice.") {
			hasIGD = true
		} else if strings.HasPrefix(name, "Device.") {
			hasDev = true
		}
	}
	if hasIGD {
		req.DataModel = "tr098"
	} else if hasDev {
		req.DataModel = "tr181"
	}

	// Fallback: some CPEs (e.g. certain ZTE F670L units) do not include
	// ModelName in the Inform ParameterList but always report ProductClass
	// in the DeviceId SOAP header. Use it as the model name when missing.
	if req.ModelName == "" && req.ProductClass != "" {
		req.ModelName = req.ProductClass
	}

	return req
}

// hasDiagnosticsCompleteEvent returns true when the Inform carries the
// "8 DIAGNOSTICS COMPLETE" event code.
func hasDiagnosticsCompleteEvent(inf *InformRequest) bool {
	if inf == nil {
		return false
	}
	for _, ev := range inf.Event.Events {
		if strings.Contains(ev.EventCode, "DIAGNOSTICS COMPLETE") ||
			ev.EventCode == "8 DIAGNOSTICS COMPLETE" {
			return true
		}
	}
	return false
}

func (h *Handler) getSessionID(r *http.Request) string {
	if c, err := r.Cookie("cwmp-session"); err == nil && c.Value != "" {
		return c.Value
	}
	return uuid.NewString()
}

func (h *Handler) writeSoapFault(w http.ResponseWriter, id, faultCode, cwmpCode, cwmpMsg string) {
	body := Body{
		Fault: &SOAPFault{
			FaultCode:   faultCode,
			FaultString: cwmpMsg,
			Detail: FaultDetail{
				CWMPFault: CWMPFault{
					FaultCode:   cwmpCode,
					FaultString: cwmpMsg,
				},
			},
		},
	}
	respXML, err := BuildEnvelope(id, body)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeXML(w, respXML)
}

func writeXML(w http.ResponseWriter, data []byte) {
	w.Header().Set("Content-Type", "text/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (h *Handler) writeSessionXML(w http.ResponseWriter, session *Session, data []byte) {
	h.bindOutboundRPCID(data, session)
	writeXML(w, data)
}

func requestID(env *Envelope) string {
	if env != nil && env.Header.ID != nil {
		return strings.TrimSpace(env.Header.ID.Value)
	}
	return ""
}

func (h *Handler) bindOutboundRPCID(xmlBytes []byte, session *Session) {
	if h == nil || h.sessionMgr == nil || session == nil || len(xmlBytes) == 0 {
		return
	}
	env, err := ParseEnvelope(xmlBytes)
	if err != nil {
		return
	}
	if id := requestID(env); id != "" {
		h.sessionMgr.BindRPCID(id, session)
	}
}

// headerID extracts the cwmp:ID from the SOAP envelope header.
// Returns empty string when the header has no ID (used for session routing).
func headerID(env *Envelope) string {
	if env != nil && env.Header.ID != nil {
		return env.Header.ID.Value
	}
	return ""
}

// responseID extracts the cwmp:ID from the SOAP envelope header, falling back
// to a new UUID when absent. Used for building SOAP response envelopes where
// a non-empty ID is required.
func responseID(env *Envelope) string {
	if id := headerID(env); id != "" {
		return id
	}
	return uuid.NewString()
}

// targetedSummonPaths returns the GPV object paths needed for a targeted summon
// and the task type that triggered it. Returns nil, "" if no targeted summon is needed.
//
//	WiFi  task → Device.WiFi.                           (TR-181)
//	           → InternetGatewayDevice.LANDevice.        (TR-098)
//	WAN   task → Device.IP.Interface. + Device.PPP.Interface. + vlan/link subtrees  (TR-181)
//	           → InternetGatewayDevice.WANDevice.        (TR-098)
func targetedSummonPaths(schemaName string, pending []*task.Task) ([]string, string) {
	isTR098 := strings.Contains(strings.ToLower(schemaName), "tr098")

	for _, pt := range pending {
		switch pt.Type {
		case task.TypeWifi:
			if isTR098 {
				return []string{"InternetGatewayDevice.LANDevice."}, string(pt.Type)
			}
			return []string{"Device.WiFi."}, string(pt.Type)
		case task.TypeWAN:
			if isTR098 {
				return []string{"InternetGatewayDevice.WANDevice."}, string(pt.Type)
			}
			return []string{
				"Device.IP.Interface.",
				"Device.PPP.Interface.",
				"Device.Ethernet.VLANTermination.",
				"Device.Ethernet.Link.",
			}, string(pt.Type)
		}
	}
	return nil, ""
}

// uiSummonPaths returns object paths needed to refresh fields shown in the web UI
// (Information/Network/WiFi/LAN/traffic-related counters), without triggering
// full GetParameterNames + many GPV batches.
// Driver extra_summon_paths are appended when a driver is provided.
func uiSummonPaths(schemaName string, drv *schema.DeviceDriver) []string {
	isTR098 := strings.Contains(strings.ToLower(schemaName), "tr098")
	var paths []string
	if isTR098 {
		paths = []string{
			"InternetGatewayDevice.DeviceInfo.",
			"InternetGatewayDevice.WANDevice.",
			"InternetGatewayDevice.LANDevice.",
			"InternetGatewayDevice.ManagementServer.",
		}
	} else {
		paths = []string{
			"Device.DeviceInfo.",
			"Device.IP.Interface.",
			"Device.PPP.Interface.",
			"Device.WiFi.",
			"Device.WiFi.AccessPoint.",
			"Device.Optical.Interface.",
			"Device.Ethernet.VLANTermination.",
			"Device.Ethernet.Link.",
			"Device.ManagementServer.",
			"Device.Hosts.",
		}
	}
	if drv != nil {
		paths = append(paths, drv.Discovery.ExtraSummonPaths...)
	}
	return paths
}

func diagnosticStatePath(diagType string, mapper datamodel.Mapper) string {
	lower := strings.ToLower(diagType)
	if lower == "traceroute" {
		return mapper.TracerouteDiagBasePath() + "DiagnosticsState"
	}
	return mapper.PingDiagBasePath() + "DiagnosticsState"
}

// buildWiFiParamsFromDriverFlow resolves WiFi parameters using a YAML flow
// from the resolved device driver (flow name: "wifi_update").
func buildWiFiParamsFromDriverFlow(
	t *task.Task,
	drv *schema.DeviceDriver,
	mapper datamodel.Mapper,
	p task.WiFiPayload,
) (map[string]string, error) {
	flow := drv.GetProvisionFlow("wifi_update")
	if flow == nil {
		return nil, fmt.Errorf("driver %s has no provision flow %q", drv.ID, "wifi_update")
	}

	bandIdx := 0
	if p.Band == "5" {
		bandIdx = 1
	}
	otherBandIdx := 1
	if bandIdx == 1 {
		otherBandIdx = 0
	}

	securityMode := ""
	if p.Security != "" {
		if p.Security == "None" {
			securityMode = "None"
		} else {
			securityMode = drv.MapSecurityMode(p.Security)
		}
	} else if p.Password != "" {
		// Keep current behavior: password-only update implies WPA2-Personal.
		securityMode = drv.MapSecurityMode("WPA2-PSK")
	}

	password := p.Password
	if securityMode == "None" {
		password = ""
	}

	enabledVal := ""
	if p.Enabled != nil {
		enabledVal = strconv.FormatBool(*p.Enabled)
	}
	channelVal := ""
	if p.Channel != 0 {
		channelVal = strconv.Itoa(p.Channel)
	}

	bandSteeringPath := strings.TrimSpace(drv.WiFi.BandSteeringPath)
	bandSteeringEnabled := ""
	if p.BandSteeringEnabled != nil && bandSteeringPath != "" {
		bandSteeringEnabled = strconv.FormatBool(*p.BandSteeringEnabled)
	}

	// When a task explicitly enables band steering, sync SSID/password/security
	// to the other radio band so both profiles stay aligned.
	steeringSync := p.BandSteeringEnabled != nil && *p.BandSteeringEnabled

	ssidPath := strings.TrimSpace(mapper.WiFiSSIDPath(bandIdx))
	securityPath := strings.TrimSpace(mapper.WiFiSecurityModePath(bandIdx))
	passwordPath := strings.TrimSpace(mapper.WiFiPasswordPath(bandIdx))
	enabledPath := strings.TrimSpace(mapper.WiFiEnabledPath(bandIdx))
	channelPath := strings.TrimSpace(mapper.WiFiChannelPath(bandIdx))

	syncSSIDPath := ""
	syncSecurityPath := ""
	syncPasswordPath := ""
	syncSSID := ""
	syncSecurityMode := ""
	syncPassword := ""
	if steeringSync {
		syncSSIDPath = strings.TrimSpace(mapper.WiFiSSIDPath(otherBandIdx))
		syncSecurityPath = strings.TrimSpace(mapper.WiFiSecurityModePath(otherBandIdx))
		syncPasswordPath = strings.TrimSpace(mapper.WiFiPasswordPath(otherBandIdx))
		syncSSID = p.SSID
		syncSecurityMode = securityMode
		syncPassword = password
	}

	// Guard against empty parameter keys: when a path is empty, force value empty
	// so ProvisionExecutor.resolveParams() drops that entry.
	valueIfPath := func(path, val string) string {
		if strings.TrimSpace(path) == "" {
			return ""
		}
		return val
	}

	inputVars := map[string]string{
		"band_steering_path":    bandSteeringPath,
		"band_steering_enabled": valueIfPath(bandSteeringPath, bandSteeringEnabled),
		"ssid_path":             ssidPath,
		"ssid":                  valueIfPath(ssidPath, p.SSID),
		"security_path":         securityPath,
		"security_mode":         valueIfPath(securityPath, securityMode),
		"password_path":         passwordPath,
		"password":              valueIfPath(passwordPath, password),
		"enabled_path":          enabledPath,
		"enabled":               valueIfPath(enabledPath, enabledVal),
		"channel_path":          channelPath,
		"channel":               valueIfPath(channelPath, channelVal),
		"sync_ssid_path":        syncSSIDPath,
		"sync_ssid":             valueIfPath(syncSSIDPath, syncSSID),
		"sync_security_path":    syncSecurityPath,
		"sync_security_mode":    valueIfPath(syncSecurityPath, syncSecurityMode),
		"sync_password_path":    syncPasswordPath,
		"sync_password":         valueIfPath(syncPasswordPath, syncPassword),
	}

	exe := schema.NewProvisionExecutor(flow, drv, inputVars)
	step := exe.CurrentStep()
	if step == nil {
		return nil, fmt.Errorf("driver wifi flow %q has no executable step", flow.ID)
	}
	if step.Kind != schema.StepSet {
		return nil, fmt.Errorf("driver wifi flow %q must start with set step", flow.ID)
	}
	return step.Params, nil
}

func unmarshalPayload(t *task.Task, dst any) error {
	if err := json.Unmarshal(t.Payload, dst); err != nil {
		return fmt.Errorf("unmarshal payload for task %s: %w", t.ID, err)
	}
	return nil
}

// buildGetParamResult converts a GetParameterValuesResponse into a flat
// map[string]string suitable for storage in Task.Result.
func buildGetParamResult(resp *GetParameterValuesResponse) map[string]string {
	out := make(map[string]string, len(resp.ParameterList.ParameterValueStructs))
	for _, pv := range resp.ParameterList.ParameterValueStructs {
		out[pv.Name] = pv.Value.Data
	}
	return out
}

func parseInt64(s string) (int64, error) {
	var v int64
	_, err := fmt.Sscanf(s, "%d", &v)
	return v, err
}

// extractCPUUsage reads CPU usage percentage from device parameters.
// It checks the driver-configured path first, then falls back to the standard
// TR-181 path. The value may be a plain integer ("42") or a multi-core string
// like "1%;2%" — the first numeric token is used.
func extractCPUUsage(params map[string]string, drv *schema.DeviceDriver) *int64 {
	paths := []string{
		"Device.DeviceInfo.ProcessStatus.CPUUsage",
		"InternetGatewayDevice.DeviceInfo.ProcessStatus.CPUUsage",
	}
	if drv != nil && drv.Discovery.SystemCPUPath != "" {
		paths = append([]string{drv.Discovery.SystemCPUPath}, paths...)
	}
	for _, p := range paths {
		raw := strings.TrimSpace(params[p])
		if raw == "" {
			continue
		}
		// Handle "core1%;core2%;…" — take first token, strip "%".
		token := strings.SplitN(raw, ";", 2)[0]
		token = strings.TrimSuffix(strings.TrimSpace(token), "%")
		if c, err := strconv.ParseInt(token, 10, 64); err == nil {
			return &c
		}
	}
	return nil
}

// patchRAMFromPct populates stats.RAMTotalKB/RAMFreeKB from a percentage path
// (e.g. "56%") when the driver provides SystemMemPctPath and standard KB paths
// returned zero. We store Total=100, Free=(100-pct) so callers can display "%".
func patchRAMFromPct(drv *schema.DeviceDriver, params map[string]string, stats *task.CPEStatsResult) {
	if drv == nil || drv.Discovery.SystemMemPctPath == "" || stats == nil {
		return
	}
	if stats.RAMTotalKB != 0 {
		return // standard paths already populated
	}
	raw := strings.TrimSpace(params[drv.Discovery.SystemMemPctPath])
	if raw == "" {
		return
	}
	raw = strings.TrimSuffix(raw, "%")
	pct, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || pct < 0 || pct > 100 {
		return
	}
	stats.RAMTotalKB = 100
	stats.RAMFreeKB = 100 - pct
}
