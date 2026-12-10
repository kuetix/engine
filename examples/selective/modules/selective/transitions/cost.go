package transitions

import (
	"fmt"
	"github.com/kuetix/engine/engine/domain"
	"github.com/kuetix/engine/engine/domain/interfaces"
	"github.com/kuetix/engine/engine/workflow"
	"math"
	"strconv"
	"strings"
)

type CostTransitions struct {
	workflow.BaseServiceTransition
	Observe func(string) error
}

func (t *CostTransitions) AcquireQuantity(quantity int64) domain.FlowStepResult {
	if err := t.Observe("AcquireQuantity"); err != nil {
		return domain.FlowStepResult{Error: err}
	}
	if quantity < 0 {
		return domain.FlowStepResult{Error: fmt.Errorf("negative quantity")}
	}
	return domain.FlowStepResult{Success: true, Response: map[string]interface{}{"quantity": quantity}}
}
func (t *CostTransitions) AcquireUnitPrice(unit_price_minor int64, currency string) domain.FlowStepResult {
	if err := t.Observe("AcquireUnitPrice"); err != nil {
		return domain.FlowStepResult{Error: err}
	}
	if unit_price_minor < 0 || currency != "USD" {
		return domain.FlowStepResult{Error: fmt.Errorf("invalid USD unit price")}
	}
	return domain.FlowStepResult{Success: true, Response: map[string]interface{}{"unit_price_minor": unit_price_minor, "currency": currency}}
}
func (t *CostTransitions) CalculateTotal(quantity, unit_price_minor int64, currency string) domain.FlowStepResult {
	if err := t.Observe("CalculateTotal"); err != nil {
		return domain.FlowStepResult{Error: err}
	}
	if quantity < 0 || unit_price_minor < 0 || currency != "USD" || (quantity > 0 && unit_price_minor > math.MaxInt64/quantity) {
		return domain.FlowStepResult{Error: fmt.Errorf("invalid inputs or total overflow")}
	}
	return domain.FlowStepResult{Success: true, Response: map[string]interface{}{"total_minor": quantity * unit_price_minor, "currency": currency}}
}
func (t *CostTransitions) RenderAnswer(total_minor int64, currency string) domain.FlowStepResult {
	if err := t.Observe("RenderAnswer"); err != nil {
		return domain.FlowStepResult{Error: err}
	}
	if total_minor < 0 || currency != "USD" {
		return domain.FlowStepResult{Error: fmt.Errorf("invalid USD total")}
	}
	digits := strconv.FormatInt(total_minor/100, 10)
	var groups []string
	for len(digits) > 3 {
		groups = append([]string{digits[len(digits)-3:]}, groups...)
		digits = digits[:len(digits)-3]
	}
	groups = append([]string{digits}, groups...)
	answer := fmt.Sprintf("Total cost: $%s.%02d", strings.Join(groups, ","), total_minor%100)
	return domain.FlowStepResult{Success: true, Response: map[string]interface{}{"answer": answer}}
}

func New() interfaces.ServiceTransitions {
	return &CostTransitions{Observe: func(string) error { return nil }}
}
