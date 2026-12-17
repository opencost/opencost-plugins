package fastlyplugin

import (
	"encoding/json"
	"fmt"
	"time"
)

// InvoicesResponse represents GET /account/billing/invoices
type InvoicesResponse struct {
	Data  []Invoice `json:"data"`
	Links Links     `json:"links"`
	Meta  Meta      `json:"meta"`
}

type Invoice struct {
	ID              string    `json:"id"`
	Type            string    `json:"type"`
	InvoiceNumber   string    `json:"invoice_number"`
	InvoiceDate     time.Time `json:"invoice_date"`
	DueDate         time.Time `json:"due_date"`
	Status          string    `json:"status"`
	Currency        string    `json:"currency"`
	Amount          float64   `json:"amount"`
	AmountWithTax   float64   `json:"amount_with_tax"`
	TaxAmount       float64   `json:"tax_amount"`
	StartingBalance float64   `json:"starting_balance"`
	EndingBalance   float64   `json:"ending_balance"`
	LineItems       []LineItem `json:"line_items"`
}

type LineItem struct {
	Description string  `json:"description"`
	Quantity    int     `json:"quantity"`
	UnitPrice   float64 `json:"unit_price"`
	Amount      float64 `json:"amount"`
	ProductID   string  `json:"product_id"`
	ServiceID   string  `json:"service_id"`
}

type Links struct {
	First string `json:"first"`
	Last  string `json:"last"`
	Prev  string `json:"prev"`
	Next  string `json:"next"`
}

type Meta struct {
	CurrentPage int `json:"current_page"`
	From        int `json:"from"`
	LastPage    int `json:"last_page"`
	Path        string `json:"path"`
	PerPage     int `json:"per_page"`
	To          int `json:"to"`
	Total       int `json:"total"`
}

// InvoiceResponse represents GET /account/billing/invoices/{id}
type InvoiceResponse struct {
	Data Invoice `json:"data"`
}

// MTDInvoiceResponse represents GET /account/billing/invoices/mtd
type MTDInvoiceResponse struct {
	Data Invoice `json:"data"`
}

// FastlyConfig holds the configuration for the Fastly plugin
type FastlyConfig struct {
	APIToken string `json:"fastly_api_token"`
	LogLevel string `json:"log_level"`
}

func (i *Invoice) String() string {
	b, _ := json.Marshal(i)
	return string(b)
}

func (li *LineItem) String() string {
	return fmt.Sprintf("%s: %.2f %s (qty: %d)", li.Description, li.Amount, li.UnitPrice, li.Quantity)
}
