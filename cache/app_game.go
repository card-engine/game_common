package cache

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/card-engine/game_common/models"
	"github.com/go-kratos/kratos/v2/log"
	"gorm.io/gorm"
)

// appGameSelectColumns 本地缓存加载列：排除 game_icon / created_at。
// updated_at 仅用于商户指纹对账，不写入缓存条目。
var appGameSelectColumns = []string{
	"id", "app_id", "game_id", "game_name", "game_full_name",
	"game_type", "game_brand", "status", "rtp", "rtp_model",
	"proxy_model", "config_json", "updated_at",
}

const (
	appGameLoadConcurrency        = 2
	appGameReconcileDirtyLimit    = 50
	appGameReconcileDirtyRatio    = 0.2
	appGameRefreshIntervalMinutes = 120
)

// appGameCacheEntry 运行时所需的精简 AppGame 字段。
type appGameCacheEntry struct {
	ID           int64
	AppId        string
	GameId       string
	GameName     string
	GameFullName string
	GameType     string
	GameBrand    string
	Status       string
	Rtp          string
	RtpModel     string
	ProxyModel   string
	ConfigJson   string
}

// appGameFingerprint 商户维度对账指纹：条数 + 最大更新时间 + 最大主键。
type appGameFingerprint struct {
	Count        int
	MaxUpdatedAt time.Time
	MaxID        int64
}

// appGameFPRow DB GROUP BY 对账结果。
type appGameFPRow struct {
	AppID        string    `gorm:"column:app_id"`
	Cnt          int64     `gorm:"column:cnt"`
	MaxUpdatedAt time.Time `gorm:"column:max_updated_at"`
	MaxID        int64     `gorm:"column:max_id"`
}

// appGameBucket 单个商户下的游戏缓存。
type appGameBucket struct {
	games map[string]*appGameCacheEntry // key: gameBrand:gameId
	fp    appGameFingerprint
}

// AppGameStore AppGame 本地内存缓存。
type AppGameStore struct {
	db     *gorm.DB
	mu     sync.RWMutex
	data   map[string]*appGameBucket // key: normalized appId
	loaded bool
}

// NewAppGameStore 创建 AppGame 本地缓存。
func NewAppGameStore(db *gorm.DB) *AppGameStore {
	return &AppGameStore{
		db:   db,
		data: make(map[string]*appGameBucket),
	}
}

func (s *AppGameStore) Name() string {
	return TypeAppGame
}

func (s *AppGameStore) RefreshInterval() time.Duration {
	return appGameRefreshIntervalMinutes * time.Minute
}

// AppGameKey 生成本地缓存查找 key（appId/brand/gameId 均 trim+小写）。
func AppGameKey(appID, gameBrand, gameID string) string {
	return cacheKeyPart(appID) + ":" + cacheKeyPart(gameBrand) + ":" + cacheKeyPart(gameID)
}

func appGameItemKey(gameBrand, gameID string) string {
	return cacheKeyPart(gameBrand) + ":" + cacheKeyPart(gameID)
}

func (e *appGameCacheEntry) toModel() *models.AppGame {
	if e == nil {
		return nil
	}
	return &models.AppGame{
		ID:           e.ID,
		AppId:        e.AppId,
		GameId:       e.GameId,
		GameName:     e.GameName,
		GameFullName: e.GameFullName,
		GameType:     e.GameType,
		GameBrand:    e.GameBrand,
		Status:       e.Status,
		Rtp:          e.Rtp,
		RtpModel:     e.RtpModel,
		ProxyModel:   e.ProxyModel,
		ConfigJson:   e.ConfigJson,
	}
}

func appGameEntryFromModel(item *models.AppGame) *appGameCacheEntry {
	if item == nil {
		return nil
	}
	return &appGameCacheEntry{
		ID:           item.ID,
		AppId:        item.AppId,
		GameId:       item.GameId,
		GameName:     item.GameName,
		GameFullName: item.GameFullName,
		GameType:     item.GameType,
		GameBrand:    item.GameBrand,
		Status:       item.Status,
		Rtp:          item.Rtp,
		RtpModel:     item.RtpModel,
		ProxyModel:   item.ProxyModel,
		ConfigJson:   item.ConfigJson,
	}
}

func fingerprintFromGames(list []models.AppGame) appGameFingerprint {
	fp := appGameFingerprint{Count: len(list)}
	for i := range list {
		if list[i].ID > fp.MaxID {
			fp.MaxID = list[i].ID
		}
		if list[i].UpdatedAt.After(fp.MaxUpdatedAt) {
			fp.MaxUpdatedAt = list[i].UpdatedAt
		}
	}
	return fp
}

func (fp appGameFingerprint) equal(other appGameFingerprint) bool {
	return fp.Count == other.Count &&
		fp.MaxID == other.MaxID &&
		fp.MaxUpdatedAt.Unix() == other.MaxUpdatedAt.Unix()
}

func fingerprintFromRow(row appGameFPRow) appGameFingerprint {
	return appGameFingerprint{
		Count:        int(row.Cnt),
		MaxUpdatedAt: row.MaxUpdatedAt,
		MaxID:        row.MaxID,
	}
}

// diffAppGameFingerprints 对比本地与 DB 指纹。
// dirty 为需要 LoadOne 的原始 appId；gone 为本地应删除的规范化 appId。
func diffAppGameFingerprints(local map[string]appGameFingerprint, remote []appGameFPRow) (dirty, gone []string) {
	seen := make(map[string]struct{}, len(remote))
	for _, row := range remote {
		norm := cacheKeyPart(row.AppID)
		if norm == "" {
			continue
		}
		seen[norm] = struct{}{}
		fp, ok := local[norm]
		if !ok || !fp.equal(fingerprintFromRow(row)) {
			dirty = append(dirty, row.AppID)
		}
	}
	for appID := range local {
		if _, ok := seen[appID]; !ok {
			gone = append(gone, appID)
		}
	}
	return dirty, gone
}

// shouldFullReloadAppGame 脏商户过多时退回全量加载，避免对账退化成大量按商户查询。
func shouldFullReloadAppGame(dirty, remoteApps int) bool {
	if dirty <= 0 {
		return false
	}
	if dirty > appGameReconcileDirtyLimit {
		return true
	}
	if remoteApps > 0 && float64(dirty)/float64(remoteApps) > appGameReconcileDirtyRatio {
		return true
	}
	return false
}

func (s *AppGameStore) findByAppID(ctx context.Context, appID string) ([]models.AppGame, error) {
	var list []models.AppGame
	err := s.db.WithContext(ctx).
		Select(appGameSelectColumns).
		Where("app_id = ?", appID).
		Find(&list).Error
	return list, err
}

func (s *AppGameStore) queryFingerprints(ctx context.Context) ([]appGameFPRow, error) {
	var rows []appGameFPRow
	err := s.db.WithContext(ctx).
		Model(&models.AppGame{}).
		Select("app_id, COUNT(*) AS cnt, MAX(updated_at) AS max_updated_at, MAX(id) AS max_id").
		Group("app_id").
		Scan(&rows).Error
	return rows, err
}

// LoadAll 启动时全量加载；已预热后改为按商户指纹对账，避免周期性拉取全表。
func (s *AppGameStore) LoadAll(ctx context.Context) error {
	s.mu.RLock()
	already := s.loaded
	s.mu.RUnlock()
	if already {
		return s.reconcile(ctx)
	}
	return s.loadAllFull(ctx)
}

func (s *AppGameStore) loadAllFull(ctx context.Context) error {
	var appIDs []string
	if err := s.db.WithContext(ctx).Model(&models.AppGame{}).
		Distinct("app_id").
		Pluck("app_id", &appIDs).Error; err != nil {
		return err
	}
	if len(appIDs) == 0 {
		s.mu.Lock()
		s.data = make(map[string]*appGameBucket)
		s.loaded = true
		s.mu.Unlock()
		log.Infof("[cache] appgame LoadAll done size=0 apps=0")
		return nil
	}

	next := make(map[string]*appGameBucket, len(appIDs))
	var nextMu sync.Mutex
	var loadedApps int64
	var totalSize int64

	sem := make(chan struct{}, appGameLoadConcurrency)
	var wg sync.WaitGroup
	errCh := make(chan error, len(appIDs))

	log.Infof("[cache] appgame LoadAll start apps=%d concurrency=%d", len(appIDs), appGameLoadConcurrency)
	for _, id := range appIDs {
		wg.Add(1)
		go func(appID string) {
			defer wg.Done()
			select {
			case <-ctx.Done():
				errCh <- ctx.Err()
				return
			case sem <- struct{}{}:
			}
			defer func() { <-sem }()

			list, err := s.findByAppID(ctx, appID)
			if err != nil {
				errCh <- fmt.Errorf("cache: appgame load appId=%s: %w", appID, err)
				return
			}

			bucket := buildAppGameBucket(list)
			nextMu.Lock()
			if bucket != nil {
				next[cacheKeyPart(appID)] = bucket
				totalSize += int64(len(bucket.games))
			}
			loadedApps++
			done := loadedApps
			nextMu.Unlock()

			if done%50 == 0 || int(done) == len(appIDs) {
				log.Infof("[cache] appgame LoadAll progress apps=%d/%d", done, len(appIDs))
			}
		}(id)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		return err
	}

	s.mu.Lock()
	s.data = next
	s.loaded = true
	s.mu.Unlock()
	log.Infof("[cache] appgame LoadAll done size=%d apps=%d", totalSize, len(appIDs))
	return nil
}

func (s *AppGameStore) snapshotFingerprints() map[string]appGameFingerprint {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]appGameFingerprint, len(s.data))
	for appID, bucket := range s.data {
		if bucket != nil {
			out[appID] = bucket.fp
		}
	}
	return out
}

func (s *AppGameStore) dropApps(appIDs []string) {
	if len(appIDs) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, appID := range appIDs {
		delete(s.data, cacheKeyPart(appID))
	}
}

func (s *AppGameStore) reconcile(ctx context.Context) error {
	remote, err := s.queryFingerprints(ctx)
	if err != nil {
		return err
	}
	local := s.snapshotFingerprints()
	dirty, gone := diffAppGameFingerprints(local, remote)
	s.dropApps(gone)

	if shouldFullReloadAppGame(len(dirty), len(remote)) {
		log.Infof("[cache] appgame reconcile fallback full reload dirty=%d remoteApps=%d gone=%d", len(dirty), len(remote), len(gone))
		return s.loadAllFull(ctx)
	}
	if len(dirty) == 0 {
		log.Infof("[cache] appgame reconcile skip dirty=0 gone=%d apps=%d", len(gone), len(remote))
		return nil
	}

	log.Infof("[cache] appgame reconcile start dirty=%d gone=%d apps=%d", len(dirty), len(gone), len(remote))
	sem := make(chan struct{}, appGameLoadConcurrency)
	var wg sync.WaitGroup
	errCh := make(chan error, len(dirty))
	for _, id := range dirty {
		wg.Add(1)
		go func(appID string) {
			defer wg.Done()
			select {
			case <-ctx.Done():
				errCh <- ctx.Err()
				return
			case sem <- struct{}{}:
			}
			defer func() { <-sem }()
			if err := s.LoadOne(ctx, appID); err != nil {
				errCh <- err
			}
		}(id)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		return err
	}
	log.Infof("[cache] appgame reconcile done dirty=%d gone=%d", len(dirty), len(gone))
	return nil
}

// LoadOne 按 appId 刷新该商户下全部 AppGame。
// key 即为 appId；DB 无记录时清除本地该 appId 的所有条目。
func (s *AppGameStore) LoadOne(ctx context.Context, key string) error {
	appID := strings.TrimSpace(key)
	if appID == "" {
		return fmt.Errorf("cache: appgame LoadOne key(appId) is empty")
	}
	list, err := s.findByAppID(ctx, appID)
	if err != nil {
		return err
	}
	s.replaceByAppID(appID, list)
	return nil
}

// Get 获取 AppGame：先读本地缓存，未命中则查 DB 并回填本地。
func (s *AppGameStore) Get(appID, gameBrand, gameID string) (*models.AppGame, bool) {
	normApp := cacheKeyPart(appID)
	itemKey := appGameItemKey(gameBrand, gameID)
	s.mu.RLock()
	if bucket := s.data[normApp]; bucket != nil {
		if v := bucket.games[itemKey]; v != nil {
			out := v.toModel()
			s.mu.RUnlock()
			return out, true
		}
	}
	s.mu.RUnlock()

	if s.db == nil {
		return nil, false
	}
	var item models.AppGame
	err := s.db.Select(appGameSelectColumns).
		Where("app_id = ? AND game_brand = ? AND game_id = ?", appID, gameBrand, gameID).
		First(&item).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, false
	}
	if err != nil {
		log.Errorf("[cache] appgame get from db failed key=%s err=%v", AppGameKey(appID, gameBrand, gameID), err)
		return nil, false
	}
	s.put(&item)
	return appGameEntryFromModel(&item).toModel(), true
}

func buildAppGameBucket(list []models.AppGame) *appGameBucket {
	if len(list) == 0 {
		return nil
	}
	bucket := &appGameBucket{
		games: make(map[string]*appGameCacheEntry, len(list)),
		fp:    fingerprintFromGames(list),
	}
	for i := range list {
		entry := appGameEntryFromModel(&list[i])
		bucket.games[appGameItemKey(entry.GameBrand, entry.GameId)] = entry
	}
	return bucket
}

func (s *AppGameStore) replaceByAppID(appID string, list []models.AppGame) {
	s.mu.Lock()
	defer s.mu.Unlock()
	norm := cacheKeyPart(appID)
	if len(list) == 0 {
		delete(s.data, norm)
		return
	}
	s.data[norm] = buildAppGameBucket(list)
}

func (s *AppGameStore) put(item *models.AppGame) {
	if item == nil {
		return
	}
	entry := appGameEntryFromModel(item)
	norm := cacheKeyPart(entry.AppId)
	itemKey := appGameItemKey(entry.GameBrand, entry.GameId)
	s.mu.Lock()
	defer s.mu.Unlock()
	bucket := s.data[norm]
	if bucket == nil {
		bucket = &appGameBucket{games: make(map[string]*appGameCacheEntry)}
		s.data[norm] = bucket
	}
	bucket.games[itemKey] = entry
}

func (s *AppGameStore) remove(key string) {
	parts := strings.SplitN(key, ":", 3)
	if len(parts) != 3 {
		return
	}
	norm := cacheKeyPart(parts[0])
	itemKey := cacheKeyPart(parts[1]) + ":" + cacheKeyPart(parts[2])
	s.mu.Lock()
	defer s.mu.Unlock()
	bucket := s.data[norm]
	if bucket == nil {
		return
	}
	delete(bucket.games, itemKey)
	if len(bucket.games) == 0 {
		delete(s.data, norm)
	}
}
