package evalsvc

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/evalsvc/stats"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// WeightNumber keeps the exact JSON number for conversion to hundredths.
type WeightNumber json.Number

func (n *WeightNumber) UnmarshalJSON(raw []byte) error {
	if len(raw) == 0 || raw[0] != '-' && (raw[0] < '0' || raw[0] > '9') {
		return errors.New("expected a numeric weight")
	}
	var value json.Number
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	*n = WeightNumber(value)
	return nil
}

func (n WeightNumber) MarshalJSON() ([]byte, error) {
	return json.Marshal(json.Number(n))
}

type WeightRequest struct {
	Quality    WeightNumber `json:"quality"`
	Cost       WeightNumber `json:"cost"`
	ActiveTime WeightNumber `json:"active_time"`
}

func (s *Service) SetWeights(ctx context.Context, owner uuid.UUID, req WeightRequest) error {
	var weights stats.WeightUnits
	for i, value := range [...]WeightNumber{req.Quality, req.Cost, req.ActiveTime} {
		units, ok := weightUnits(json.Number(value))
		if !ok {
			return ErrInvalidRequest
		}
		weights[i] = units
	}
	if weights[0]+weights[1]+weights[2] == 0 {
		return ErrInvalidRequest
	}
	return s.q.UpsertEvalWeights(ctx, store.UpsertEvalWeightsParams{
		OwnerUserID: owner, Quality: weights[0], Cost: weights[1], ActiveTime: weights[2],
	})
}

// weightUnits parses hundredths without rounding or building an exponent-sized number.
func weightUnits(value json.Number) (int16, bool) {
	raw := value.String()
	if raw == "" {
		return 0, false
	}
	if _, err := json.Marshal(value); err != nil {
		return 0, false
	}
	mantissa, exponent, hasExponent := strings.Cut(strings.ToLower(raw), "e")
	integer, fraction, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(strings.TrimPrefix(integer, "-")+fraction, "0")
	if digits == "" {
		return 0, true
	}
	if raw[0] == '-' {
		return 0, false
	}
	trimmed := strings.TrimRight(digits, "0")
	shift := 2 - len(fraction) + len(digits) - len(trimmed)
	if hasExponent {
		power, err := strconv.Atoi(exponent)
		if err != nil || power < -len(raw)-2 || power > len(raw)+4 {
			return 0, false
		}
		shift += power
	}
	if shift < 0 || len(trimmed)+shift > 5 {
		return 0, false
	}
	units, err := strconv.ParseInt(trimmed+strings.Repeat("0", shift), 10, 16)
	if err != nil || units > 10000 {
		return 0, false
	}
	return int16(units), true
}

func loadComparisonWeights(ctx context.Context, q *store.Queries, owner uuid.UUID) (stats.WeightUnits, string, error) {
	row, err := q.GetEvalWeights(ctx, owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return stats.WeightUnits{10000, 10000, 10000}, "default", nil
	}
	if err != nil {
		return stats.WeightUnits{}, "", err
	}
	return stats.WeightUnits{row.Quality, row.Cost, row.ActiveTime}, "saved", nil
}
