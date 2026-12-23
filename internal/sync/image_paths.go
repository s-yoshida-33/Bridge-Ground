package sync

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"bridge-ground/internal/logging"
	"bridge-ground/internal/models"
)

// フロアガイドのアプリ（Gido・Gido-Touch・Gido-Touch-Mini・Grain-Link・WONDER MAP TOUCH）が使わないため、
// ダウンロードしなくなった画像の LocalPath の列（Issue #24）。リモートの値（JSON の元のパス）は残す。
//
// 使っているのは、shops の photo1・photo2・shopLogo と、その ThumbW640（Grain-Link）、
// event-news と shop-news の photo1（Gido-Touch-Mini）だけ。
var excludedImagePathColumns = []struct{ table, columns string }{
	{"shops", "shop_logo_thumb_640x640_local_path = '', shop_logo_thumb_640x640_remote_url = ''"},
	{"shop_news", "shop_logo_local_path = '', shop_logo_remote_url = ''"},
	{"specials", "special_image_local_path = '', special_image2_local_path = '', special_image_remote_url = '', shop_logo_local_path = ''"},
	{"sales", "sale_title_image_local_path = '', shop_logo_local_path = '', shop_logo_remote_url = ''"},
}

// clearExcludedImagePaths は、ダウンロードしなくなった画像の LocalPath を空にする。変更の無いレコードは
// 取り込み直さないため、修正前にダウンロードした分は、ここで空にしないとファイルが残り続ける。
func (m *Manager) clearExcludedImagePaths() {
	for _, e := range excludedImagePathColumns {
		res, err := m.DB.Conn.Exec(fmt.Sprintf("UPDATE %s SET %s", e.table, e.columns))
		if err != nil {
			logging.Warn("CLEANUP", fmt.Sprintf("Failed to clear unused image paths in %s: %v", e.table, err))
			continue
		}
		if n, err := res.RowsAffected(); err == nil && n > 0 {
			fmt.Printf("[Cleanup] Cleared unused image paths in %s (%d rows)\n", e.table, n)
		}
	}
}

// shopImagePaths は、店のダウンロードする画像の保存先（LocalPath）。
type shopImagePaths struct {
	photo1, photo2, shopLogo, photo1W640, photo2W640, shopLogoW640 string
}

// expectedShopImagePaths は、今の決め方での店の画像の保存先。
func (m *Manager) expectedShopImagePaths(baseFileDir string, item models.ShopItem) shopImagePaths {
	local := func(raw string) string { return m.resolveImageLocalPath(baseFileDir, "shops", item.ShopID, raw) }
	return shopImagePaths{
		photo1:       local(item.Photo1),
		photo2:       local(item.Photo2),
		shopLogo:     local(item.ShopLogo),
		photo1W640:   local(item.Photo1ThumbW640),
		photo2W640:   local(item.Photo2ThumbW640),
		shopLogoW640: local(item.ShopLogoThumbW640),
	}
}

// loadShopImageLocalPaths は、DB に保存してある店の画像の保存先。
func (m *Manager) loadShopImageLocalPaths() map[string]shopImagePaths {
	result := make(map[string]shopImagePaths)
	rows, err := m.DB.Conn.Query(`SELECT shop_id,
		COALESCE(photo1_local_path,''), COALESCE(photo2_local_path,''), COALESCE(shop_logo_local_path,''),
		COALESCE(photo1_thumb_w640_local_path,''), COALESCE(photo2_thumb_w640_local_path,''), COALESCE(shop_logo_thumb_w640_local_path,'')
		FROM shops`)
	if err != nil {
		fmt.Printf("Warning: Failed to load shop image paths: %v\n", err)
		return result
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var p shopImagePaths
		if err := rows.Scan(&id, &p.photo1, &p.photo2, &p.shopLogo, &p.photo1W640, &p.photo2W640, &p.shopLogoW640); err == nil {
			result[id] = p
		}
	}
	return result
}

var unsafeFileNameChars = regexp.MustCompile(`[^A-Za-z0-9]+`)

// fileNameWithQuery は、画像のパスにクエリ（`photo1.png?width=640` など、外部連携 API の仕様書の形式）が
// あるとき、それをファイル名に含める（`photo1_width-640.png`）。元の画像と同じファイル名にならず、
// Windows で使えない `?` も入らない。クエリが無ければ、ファイル名はそのまま。
func fileNameWithQuery(filename, query string) string {
	suffix := strings.Trim(unsafeFileNameChars.ReplaceAllString(query, "-"), "-")
	if suffix == "" {
		return filename
	}
	ext := filepath.Ext(filename)
	return strings.TrimSuffix(filename, ext) + "_" + suffix + ext
}

// newsImageJobs は、ニュースの画像のダウンロード（Issue #24）。横幅1080pxのサムネイル（photo1ThumbW1080）が
// あればそれだけをダウンロードし、photo1 はダウンロードしない（LocalPath を空にする）。サムネイルが無いときだけ
// photo1 をダウンロードする。WSC の WEB フィードも、ニュースの画像は photo1ThumbW1080 を使う。
func (m *Manager) newsImageJobs(baseFileDir, subDir, itemID, photo1 string, photo1RemoteURL, photo1LocalPath *string,
	thumbW1080 string, thumbW1080LocalPath *string) []DownloadJob {
	*photo1RemoteURL, *photo1LocalPath, *thumbW1080LocalPath = "", "", ""
	if photo1 != "" {
		*photo1RemoteURL = m.resolveURL(photo1)
	}
	switch {
	case thumbW1080 != "":
		*thumbW1080LocalPath = m.resolveImageLocalPath(baseFileDir, subDir, itemID, thumbW1080)
		return []DownloadJob{{RemoteURL: m.resolveURL(thumbW1080), LocalPath: *thumbW1080LocalPath}}
	case photo1 != "":
		*photo1LocalPath = m.resolveImageLocalPath(baseFileDir, subDir, itemID, photo1)
		return []DownloadJob{{RemoteURL: *photo1RemoteURL, LocalPath: *photo1LocalPath}}
	}
	return nil
}

// skipEmptyList は、一覧が 0 件なら true を返す（Issue #24）。取り込み元の DB が止まっている間は、エラーではなく
// 0 件の成功が返る。そのまま取り込むと全件を削除し、手元の画像もクリーンアップで消えるため、今のデータを変えずに
// 飛ばす。[holdsImages]（店・ニュース）なら、この同期ではクリーンアップもしない。
// 特集・セールは、0 件がふつうにあり、画像もダウンロードしないため、ここを通さない。
func (m *Manager) skipEmptyList(name string, count int, holdsImages bool) bool {
	if count > 0 {
		return false
	}
	if holdsImages {
		m.emptyLists = append(m.emptyLists, name)
	}
	logging.Warn("SYNC", fmt.Sprintf("Received an empty %s list; keeping the current data (sync skipped)", name))
	return true
}
