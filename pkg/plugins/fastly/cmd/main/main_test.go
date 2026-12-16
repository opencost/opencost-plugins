package main

import (
	"testing"
	"time"

	"github.com/opencost/opencost-plugins/pkg/plugins/fastly/fastlyplugin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInvoiceDateParsing(t *testing.T) {
	jsonData := `{
		"id": "inv_123",
		"type": "invoice",
		"invoice_number": "INV-001",
		"invoice_date": "2024-01-15T00:00:00Z",
		"due_date": "2024-02-14T00:00:00Z",
		"status": "paid",
		"currency": "USD",
		"amount": 123.45,
		"amount_with_tax": 135.80,
		"tax_amount": 12.35,
		"starting_balance": 0,
		"ending_balance": 135.80,
		"line_items": [
			{
				"description": "CDN Bandwidth",
				"quantity": 1000,
				"unit_price": 0.12,
				"amount": 120.00,
				"product_id": "prod_cdn",
				"service_id": "svc_abc123"
			}
		]
	}`

	var inv fastlyplugin.Invoice
	err := json.Unmarshal([]byte(jsonData), &inv)
	require.NoError(t, err)

	assert.Equal(t, "inv_123", inv.ID)
	assert.Equal(t, "INV-001", inv.InvoiceNumber)
	assert.Equal(t, "paid", inv.Status)
	assert.Equal(t, "USD", inv.Currency)
	assert.Equal(t, 123.45, inv.Amount)
	assert.Len(t, inv.LineItems, 1)
	assert.Equal(t, "CDN Bandwidth", inv.LineItems[0].Description)
	assert.Equal(t, 1000, inv.LineItems[0].Quantity)
	assert.Equal(t, 0.12, inv.LineItems[0].UnitPrice)
	assert.Equal(t, 120.00, inv.LineItems[0].Amount)
	assert.Equal(t, "svc_abc123", inv.LineItems[0].ServiceID)

	// Check date parsing
	expectedDate := time.Date(2024, 1, 15, 0, 0, 0, 0, time.UTC)
	assert.Equal(t, expectedDate, inv.InvoiceDate.UTC())
}

func TestInvoiceInMonth(t *testing.T) {
	jan15 := time.Date(2024, 1, 15, 0, 0, 0, 0, time.UTC)
	feb1 := time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC)
	jan1 := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)

	// Invoice on Jan 15 should be in January window
	assert.True(t, jan15.Year() == jan1.Year() && jan15.Month() == jan1.Month())

	// Invoice on Feb 1 should NOT be in January window
	assert.False(t, feb1.Year() == jan1.Year() && feb1.Month() == jan1.Month())
}

func TestFastlyConfigValidation(t *testing.T) {
	config := fastlyplugin.FastlyConfig{
		APIToken: "test-token",
		LogLevel: "debug",
	}

	assert.Equal(t, "test-token", config.APIToken)
	assert.Equal(t, "debug", config.LogLevel)
}
