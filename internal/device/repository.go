package device

import (
	"context"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const collectionName = "devices"

type mongoRepository struct {
	col *mongo.Collection
}

// NewMongoRepository creates a new MongoDB-backed Repository and ensures
// indexes are created before returning.
func NewMongoRepository(ctx context.Context, db *mongo.Database) (Repository, error) {
	col := db.Collection(collectionName)
	r := &mongoRepository{col: col}
	if err := r.createIndexes(ctx); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *mongoRepository) createIndexes(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	indexes := []mongo.IndexModel{
		{
			Keys:    bson.D{{Key: "serial", Value: 1}},
			Options: options.Index().SetUnique(true).SetName("serial_unique"),
		},
		{
			Keys:    bson.D{{Key: "online", Value: 1}, {Key: "last_inform", Value: -1}},
			Options: options.Index().SetName("online_last_inform"),
		},
		{
			Keys:    bson.D{{Key: "wan_ip", Value: 1}},
			Options: options.Index().SetName("wan_ip"),
		},
	}

	_, err := r.col.Indexes().CreateMany(ctx, indexes)
	return err
}

// Upsert inserts or updates a device identified by its serial number.
func (r *mongoRepository) Upsert(ctx context.Context, req *UpsertRequest) (*Device, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	now := time.Now().UTC()

	filter := bson.M{"serial": req.Serial}

	setFields := bson.M{
		"serial":        req.Serial,
		"oui":           req.OUI,
		"manufacturer":  req.Manufacturer,
		"product_class": req.ProductClass,
		"data_model":    req.DataModel,
		"schema":        req.Schema,
		"bl_version":    req.BLVersion,

		"online":      true,
		"last_inform": now,
		"updated_at":  now,
	}
	// Only overwrite ip_address/wan_ip when the Inform provides a non-empty value;
	// otherwise summon-derived values (from UpdateInfo) would be erased on every Inform
	// for devices that report minimal params (e.g. Ruijie EW3000P — only 7 Inform params).
	if req.IPAddress != "" {
		setFields["ip_address"] = req.IPAddress
	}
	if req.WANIP != "" {
		setFields["wan_ip"] = req.WANIP
	}
	// Only overwrite these fields when the Inform provides non-empty values;
	// otherwise summon-based values (UpdateInfo) would be erased on every Inform.
	if req.ModelName != "" {
		setFields["model_name"] = req.ModelName
	}
	if req.SWVersion != "" {
		setFields["sw_version"] = req.SWVersion
	}
	if req.HWVersion != "" {
		setFields["hw_version"] = req.HWVersion
	}

	// Only overwrite system fields when the CPE reports them.
	if req.UptimeSeconds > 0 {
		setFields["uptime_seconds"] = req.UptimeSeconds
	}
	if req.RAMTotal > 0 {
		setFields["ram_total"] = req.RAMTotal
	}
	if req.RAMFree > 0 {
		setFields["ram_free"] = req.RAMFree
	}
	if req.ACSURL != "" {
		setFields["acs_url"] = req.ACSURL
	}

	// The pipeline merges literal TR-069 keys (including dots) in one write.
	// Wrap device-supplied values so MongoDB never interprets them as expressions.
	for key, value := range setFields {
		setFields[key] = bson.M{"$literal": value}
	}
	setFields["created_at"] = bson.M{"$ifNull": bson.A{"$created_at", now}}
	setFields["tags"] = bson.M{"$ifNull": bson.A{"$tags", bson.A{}}}
	setFields["parameters"] = mergeParameterFields(req.Parameters)
	update := mongo.Pipeline{bson.D{{Key: "$set", Value: setFields}}}

	opts := options.FindOneAndUpdate().
		SetUpsert(true).
		SetReturnDocument(options.After)

	var device Device
	if err := r.col.FindOneAndUpdate(ctx, filter, update, opts).Decode(&device); err != nil {
		return nil, err
	}
	return &device, nil
}

// UpdateInfo merges rich sub-documents (WAN, LAN, WiFi, connected hosts) into
// the device document without touching other fields.
func (r *mongoRepository) UpdateInfo(ctx context.Context, serial string, upd InfoUpdate) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	setFields := bson.M{"updated_at": time.Now().UTC()}

	if upd.UptimeSeconds != nil {
		setFields["uptime_seconds"] = *upd.UptimeSeconds
	}
	if upd.RAMTotal != nil {
		setFields["ram_total"] = *upd.RAMTotal
	}
	if upd.RAMFree != nil {
		setFields["ram_free"] = *upd.RAMFree
	}
	if upd.CPUUsage != nil {
		setFields["cpu_usage"] = *upd.CPUUsage
	}
	if upd.ACSURL != nil {
		setFields["acs_url"] = *upd.ACSURL
	}
	if upd.IPAddress != nil {
		setFields["ip_address"] = *upd.IPAddress
	}
	if upd.WANIP != nil {
		setFields["wan_ip"] = *upd.WANIP
	}
	if upd.ModelName != nil && *upd.ModelName != "" {
		setFields["model_name"] = *upd.ModelName
	}
	if upd.SWVersion != nil && *upd.SWVersion != "" {
		setFields["sw_version"] = *upd.SWVersion
	}
	if upd.HWVersion != nil && *upd.HWVersion != "" {
		setFields["hw_version"] = *upd.HWVersion
	}
	if upd.WANs != nil {
		setFields["wans"] = upd.WANs
		if len(upd.WANs) > 0 {
			setFields["wan"] = upd.WANs[0]
		} else {
			setFields["wan"] = nil
		}
	}
	if upd.LAN != nil {
		setFields["lan"] = upd.LAN
	}
	if upd.WiFi24 != nil {
		setFields["wifi_24"] = upd.WiFi24
	}
	if upd.WiFi5 != nil {
		setFields["wifi_5"] = upd.WiFi5
	}
	if upd.ConnectedHosts != nil {
		setFields["connected_hosts"] = upd.ConnectedHosts
	}

	if len(setFields) == 1 {
		return nil // nothing to update
	}

	_, err := r.col.UpdateOne(
		ctx,
		bson.M{"serial": serial},
		bson.M{"$set": setFields},
	)
	return err
}

// FindBySerial returns a device by its serial number.
func (r *mongoRepository) FindBySerial(ctx context.Context, serial string) (*Device, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	var device Device
	if err := r.col.FindOne(ctx, bson.M{"serial": serial}).Decode(&device); err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, nil
		}
		return nil, err
	}
	return &device, nil
}

// Find returns a paginated list of devices matching the given filter.
func (r *mongoRepository) Find(ctx context.Context, filter DeviceFilter, skip, limit int64) ([]*Device, int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	query := bson.M{}

	if filter.Online != nil {
		query["online"] = *filter.Online
	}
	if filter.Manufacturer != "" {
		query["manufacturer"] = filter.Manufacturer
	}
	if filter.ModelName != "" {
		query["model_name"] = filter.ModelName
	}
	if filter.Tag != "" {
		query["tags"] = filter.Tag
	}
	if filter.WANIP != "" {
		query["wan_ip"] = filter.WANIP
	}
	if filter.Serial != "" {
		query["serial"] = filter.Serial
	}

	total, err := r.col.CountDocuments(ctx, query)
	if err != nil {
		return nil, 0, err
	}

	opts := options.Find().
		SetSkip(skip).
		SetLimit(limit).
		SetSort(bson.D{{Key: "last_inform", Value: -1}})

	cursor, err := r.col.Find(ctx, query, opts)
	if err != nil {
		return nil, 0, err
	}
	defer cursor.Close(ctx)

	var devices []*Device
	if err := cursor.All(ctx, &devices); err != nil {
		return nil, 0, err
	}
	return devices, total, nil
}

// UpdateTags replaces the tags array for the given device.
func (r *mongoRepository) UpdateTags(ctx context.Context, serial string, tags []string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	_, err := r.col.UpdateOne(
		ctx,
		bson.M{"serial": serial},
		bson.M{"$set": bson.M{"tags": tags, "updated_at": time.Now().UTC()}},
	)
	return err
}

// Delete removes a device by serial number.
func (r *mongoRepository) Delete(ctx context.Context, serial string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	_, err := r.col.DeleteOne(ctx, bson.M{"serial": serial})
	return err
}

// MarkStaleOffline sets online=false for all devices whose last_inform is
// older than olderThan. Returns the number of documents updated.
func (r *mongoRepository) MarkStaleOffline(ctx context.Context, olderThan time.Time) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	res, err := r.col.UpdateMany(
		ctx,
		bson.M{
			"online":      true,
			"last_inform": bson.M{"$lt": olderThan},
		},
		bson.M{"$set": bson.M{"online": false, "updated_at": time.Now().UTC()}},
	)
	if err != nil {
		return 0, err
	}
	return res.ModifiedCount, nil
}

// SetOnline updates the online status of a device.
func (r *mongoRepository) SetOnline(ctx context.Context, serial string, online bool) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	_, err := r.col.UpdateOne(
		ctx,
		bson.M{"serial": serial},
		bson.M{"$set": bson.M{"online": online, "updated_at": time.Now().UTC()}},
	)
	return err
}

// UpdateParameters replaces the device's stored parameters map with the given map.
func (r *mongoRepository) UpdateParameters(ctx context.Context, serial string, params map[string]string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	_, err := r.col.UpdateOne(
		ctx,
		bson.M{"serial": serial},
		bson.M{"$set": bson.M{
			"parameters": params,
			"updated_at": time.Now().UTC(),
		}},
	)
	return err
}

func mergeParameterFields(params map[string]string) bson.M {
	return bson.M{"$mergeObjects": bson.A{"$parameters", bson.M{"$literal": params}}}
}

// MergeParameters updates just the reported keys without losing concurrent Informs.
func (r *mongoRepository) MergeParameters(ctx context.Context, serial string, params map[string]string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	update := mongo.Pipeline{bson.D{{Key: "$set", Value: bson.M{
		"parameters": mergeParameterFields(params), "updated_at": time.Now().UTC(),
	}}}}
	_, err := r.col.UpdateOne(ctx, bson.M{"serial": serial}, update)
	return err
}
