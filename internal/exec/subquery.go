package exec

import (
	"io"

	"github.com/Jason-Muxin-Han/tessera/internal/plan"
	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

// subqueryRunner evaluates subqueries on behalf of expression evaluation.
// Uncorrelated subqueries run once and their result is cached; correlated
// ones are re-executed against the enclosing row.
type subqueryRunner struct {
	ctx     *Context
	scalar  map[*plan.ScalarSub]types.Value
	exists  map[*plan.ExistsSub]bool
	in      map[*plan.InSub][]types.Value
	inNulls map[*plan.InSub]bool
}

func (s *subqueryRunner) run(node plan.Node) ([]Row, error) {
	op, err := Build(node, s.ctx)
	if err != nil {
		return nil, err
	}
	return Collect(op)
}

func (s *subqueryRunner) Scalar(sub *plan.ScalarSub, outer []types.Value) (types.Value, error) {
	if !sub.Correlated {
		if v, ok := s.scalar[sub]; ok {
			return v, nil
		}
	}
	saved := s.ctx.Outer
	s.ctx.Outer = outer
	rows, err := s.run(sub.Sub)
	s.ctx.Outer = saved
	if err != nil {
		return types.Value{}, err
	}
	v := types.Null()
	if len(rows) > 0 && len(rows[0]) > 0 {
		v = rows[0][0]
	}
	if !sub.Correlated {
		s.scalar[sub] = v
	}
	return v, nil
}

func (s *subqueryRunner) Exists(sub *plan.ExistsSub, outer []types.Value) (bool, error) {
	if !sub.Correlated {
		if v, ok := s.exists[sub]; ok {
			return v, nil
		}
	}
	saved := s.ctx.Outer
	s.ctx.Outer = outer
	op, err := Build(sub.Sub, s.ctx)
	if err != nil {
		s.ctx.Outer = saved
		return false, err
	}
	found := false
	if err := op.Open(); err == nil {
		_, err = op.Next()
		found = err == nil
		op.Close()
	}
	s.ctx.Outer = saved
	if err != nil && err != io.EOF {
		return false, err
	}
	if !sub.Correlated {
		s.exists[sub] = found
	}
	return found, nil
}

func (s *subqueryRunner) In(sub *plan.InSub, outer []types.Value, v types.Value) (bool, bool, error) {
	var values []types.Value
	sawNull := false
	cached := !sub.Correlated
	if cached {
		if vals, ok := s.in[sub]; ok {
			values, sawNull = vals, s.inNulls[sub]
		}
	}
	if values == nil {
		saved := s.ctx.Outer
		s.ctx.Outer = outer
		rows, err := s.run(sub.Sub)
		s.ctx.Outer = saved
		if err != nil {
			return false, false, err
		}
		values = make([]types.Value, 0, len(rows))
		for _, r := range rows {
			if len(r) == 0 {
				continue
			}
			if r[0].IsNull() {
				sawNull = true
				continue
			}
			values = append(values, r[0])
		}
		if cached {
			s.in[sub] = values
			s.inNulls[sub] = sawNull
		}
	}
	for _, candidate := range values {
		if types.Compare(v, candidate) == 0 {
			return true, sawNull, nil
		}
	}
	return false, sawNull, nil
}
