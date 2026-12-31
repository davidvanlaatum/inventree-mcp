package inventree

// StockItemFieldClass records the approved handling for every field in the
// pinned StockItem serializer. The inventory is intentionally
// exhaustive so schema drift cannot silently widen exact stock-item output.
type StockItemFieldClass string

const (
	StockItemFieldExposed        StockItemFieldClass = "exposed"
	StockItemFieldSeparateLookup StockItemFieldClass = "separate_lookup"
	StockItemFieldDeferred       StockItemFieldClass = "deferred"
	StockItemFieldWriteOnly      StockItemFieldClass = "write_only"
	StockItemFieldExcluded       StockItemFieldClass = "excluded"
)

var StockItemFieldInventory = map[string]StockItemFieldClass{
	"duplicate":                StockItemFieldWriteOnly,
	"pk":                       StockItemFieldExposed,
	"part":                     StockItemFieldExposed,
	"quantity":                 StockItemFieldExposed,
	"serial":                   StockItemFieldExposed,
	"batch":                    StockItemFieldExposed,
	"location":                 StockItemFieldExposed,
	"belongs_to":               StockItemFieldExposed,
	"build":                    StockItemFieldExposed,
	"consumed_by":              StockItemFieldExposed,
	"consumed_by_detail":       StockItemFieldSeparateLookup,
	"customer":                 StockItemFieldExposed,
	"delete_on_deplete":        StockItemFieldExposed,
	"expiry_date":              StockItemFieldExposed,
	"in_stock":                 StockItemFieldExposed,
	"is_building":              StockItemFieldExposed,
	"link":                     StockItemFieldExposed,
	"owner":                    StockItemFieldExposed,
	"effective_owner":          StockItemFieldDeferred,
	"packaging":                StockItemFieldExposed,
	"parent":                   StockItemFieldExposed,
	"project_code":             StockItemFieldDeferred,
	"project_code_detail":      StockItemFieldDeferred,
	"project_code_label":       StockItemFieldDeferred,
	"purchase_order":           StockItemFieldExposed,
	"purchase_order_reference": StockItemFieldExposed,
	"sales_order":              StockItemFieldExposed,
	"sales_order_reference":    StockItemFieldExposed,
	"status":                   StockItemFieldExposed,
	"status_text":              StockItemFieldExposed,
	"status_custom_key":        StockItemFieldExposed,
	"supplier_part":            StockItemFieldExposed,
	"SKU":                      StockItemFieldExposed,
	"MPN":                      StockItemFieldExposed,
	// barcode_hash stays excluded by design: F-S99 derives a computed
	// has_barcode bool from it instead (see GetStockItemDetail), rather than
	// reclassifying barcode_hash itself.
	"barcode_hash":            StockItemFieldExcluded,
	"creation_date":           StockItemFieldExposed,
	"stocktake_date":          StockItemFieldExposed,
	"updated":                 StockItemFieldExposed,
	"purchase_price":          StockItemFieldExposed,
	"purchase_price_currency": StockItemFieldExposed,
	"use_pack_size":           StockItemFieldWriteOnly,
	"serial_numbers":          StockItemFieldWriteOnly,
	"allocated":               StockItemFieldExposed,
	"expired":                 StockItemFieldExposed,
	"installed_items":         StockItemFieldExposed,
	"child_items":             StockItemFieldExposed,
	"stale":                   StockItemFieldExposed,
	"location_detail":         StockItemFieldSeparateLookup,
	"location_path":           StockItemFieldExposed,
	"part_detail":             StockItemFieldSeparateLookup,
	"supplier_part_detail":    StockItemFieldSeparateLookup,
	"tags":                    StockItemFieldExposed,
	// tests is a nested embedded array of StockItemTestResult; F-S100 exposes
	// it through the dedicated search_stock_item_test_results/
	// get_stock_item_test_result tools instead of embedding it here, the
	// same separate_lookup treatment as location_detail/part_detail/
	// supplier_part_detail above.
	"tests": StockItemFieldSeparateLookup,
}
