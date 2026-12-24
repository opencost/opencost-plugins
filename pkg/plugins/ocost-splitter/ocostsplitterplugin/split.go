package ocostsplitter

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Splitter splits shared/unattributed pool costs across allocations
type Splitter struct {
	config   *OcostSplitterConfig
	mu       sync.RWMutex
	healthy  bool
	lastErr  error
	stopChan chan struct{}
	doneChan chan struct{}
}

// SplitResult contains the result of a split operation
type SplitResult struct {
	Allocations []Allocation
	Rows        []Row
	TotalPool   float64
	TotalSplit  float64
	Timestamp   time.Time
}

// NewSplitter creates a new cost splitter
func NewSplitter(config *OcostSplitterConfig) *Splitter {
	return &Splitter{
		config:   config,
		healthy:  true,
		stopChan: make(chan struct{}),
		doneChan: make(chan struct{}),
	}
}

// Start begins the health check loop
func (s *Splitter) Start(ctx context.Context) {
	go s.healthCheckLoop(ctx)
}

// Stop signals the health check loop to stop
func (s *Splitter) Stop() {
	close(s.stopChan)
	<-s.doneChan
}

// IsHealthy returns whether the splitter is currently healthy
func (s *Splitter) IsHealthy() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.healthy
}

// LastError returns the last error encountered by the splitter
func (s *Splitter) LastError() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastErr
}

// healthCheckLoop periodically checks the health of the splitter
func (s *Splitter) healthCheckLoop(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	defer close(s.doneChan)

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stopChan:
			return
		case <-ticker.C:
			s.checkHealth()
		}
	}
}

// CheckHealth verifies the splitter is in a valid state
func (s *Splitter) CheckHealth() {
	s.checkHealth()
}

// checkHealth verifies the splitter is in a valid state
func (s *Splitter) checkHealth() {
	if s.config == nil {
		s.setUnhealthy(errors.New("splitter config is nil"))
		return
	}

	if s.config.SplitRatio < 0 || s.config.SplitRatio > 1 {
		s.setUnhealthy(fmt.Errorf("invalid split ratio: %f (must be between 0 and 1)", s.config.SplitRatio))
		return
	}

	s.mu.Lock()
	if !s.healthy {
		s.healthy = true
		s.lastErr = nil
	}
	s.mu.Unlock()
}

// setUnhealthy marks the splitter as unhealthy with the given error
func (s *Splitter) setUnhealthy(err error) {
	s.mu.Lock()
	s.healthy = false
	s.lastErr = err
	s.mu.Unlock()
}

// Split distributes pool costs across allocations based on the configured split ratio
func (s *Splitter) Split(allocations []Allocation, poolCost float64) (*SplitResult, error) {
	s.mu.RLock()
	if !s.healthy {
		s.mu.RUnlock()
		return nil, fmt.Errorf("splitter is unhealthy: %v", s.lastErr)
	}
	s.mu.RUnlock()

	if s.config == nil {
		return nil, errors.New("splitter config is nil")
	}

	if len(allocations) == 0 {
		return &SplitResult{
			Allocations: allocations,
			Rows:        BuildRows(allocations),
			TotalPool:   poolCost,
			TotalSplit:  0,
			Timestamp:   time.Now(),
		}, nil
	}

	if poolCost <= 0 {
		result := &SplitResult{
			Allocations: allocations,
			Rows:        BuildRows(allocations),
			TotalPool:   poolCost,
			TotalSplit:  0,
			Timestamp:   time.Now(),
		}
		return result, nil
	}

	// Calculate total cost basis for proportional splitting
	var totalCost float64
	for _, alloc := range allocations {
		totalCost += alloc.Cost
	}

	// If no cost basis, split equally
	if totalCost == 0 {
		equalShare := poolCost / float64(len(allocations))
		for i := range allocations {
			allocations[i].SharedCost = equalShare
		}
	} else {
		// Split pool cost proportionally based on existing cost
		ratio := s.config.SplitRatio
		splitAmount := poolCost * ratio

		for i := range allocations {
			proportion := allocations[i].Cost / totalCost
			allocations[i].SharedCost = splitAmount * proportion
		}
	}

	rows := BuildRows(allocations)

	// Validate all rows
	for _, row := range rows {
		if err := ValidateRow(row); err != nil {
			s.setUnhealthy(err)
			return nil, fmt.Errorf("validation failed: %w", err)
		}
	}

	var totalSplit float64
	for _, alloc := range allocations {
		totalSplit += alloc.SharedCost
	}

	s.mu.Lock()
	s.healthy = true
	s.lastErr = nil
	s.mu.Unlock()

	return &SplitResult{
		Allocations: allocations,
		Rows:        rows,
		TotalPool:   poolCost,
		TotalSplit:  totalSplit,
		Timestamp:   time.Now(),
	}, nil
}

// Reconnect attempts to restore the splitter to a healthy state
func (s *Splitter) Reconnect(ctx context.Context) error {
	s.mu.Lock()
	if s.healthy {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.stopChan:
			return errors.New("splitter stopped")
		case <-time.After(5 * time.Second):
		}

		s.checkHealth()
		if s.IsHealthy() {
			return nil
		}
	}
}

// SplitWithReconnection splits with automatic reconnection on failure
func (s *Splitter) SplitWithReconnection(ctx context.Context, allocations []Allocation, poolCost float64) (*SplitResult, error) {
	result, err := s.Split(allocations, poolCost)
	if err == nil {
		return result, nil
	}

	// Attempt reconnection
	if reconnectErr := s.Reconnect(ctx); reconnectErr != nil {
		return nil, fmt.Errorf("split failed: %v; reconnection failed: %v", err, reconnectErr)
	}

	// Retry the split
	result, err = s.Split(allocations, poolCost)
	if err != nil {
		return nil, fmt.Errorf("split failed after reconnection: %v", err)
	}

	return result, nil
}
