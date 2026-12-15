package config

import (
	"fmt"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
)

// The evaluation budget. A #guest-init document is evaluated at every boot,
// before the once-per-instance marker can gate anything, so evaluation itself
// must be bounded, not only its result: a few kilobytes of source can otherwise
// ask for gigabytes (a chain of locals that each double the previous, a
// format width of 200 million, a 1000 x 1000 product, a nested for).
const (
	// MaxEvalBytes is the total budget of one Parse call: the sum, over every
	// value produced during evaluation (each template part, local, collection
	// element, function result, for-expression iteration), of its size plus
	// valueOverhead. Whatever the source does, evaluation holds at most about
	// this much, and does at most this much work.
	MaxEvalBytes = 16 << 20
	// MaxValueBytes caps the size of one value (a local, a function result).
	MaxValueBytes = 2 * MaxFileBytes
	// MaxProduct caps the element count of setproduct's result.
	MaxProduct = 1 << 12
	// maxFormatWidth caps every width and precision of format and formatlist.
	maxFormatWidth = 4096
	// valueOverhead is charged per value on top of its payload: a cty value,
	// and the evaluation context the HCL for-expression builds for each
	// iteration, are far larger than the bytes they carry.
	valueOverhead = 256
)

// meter counts what evaluation has produced.
type meter struct {
	used int64
}

func (m *meter) errBudget(what string) error {
	return fmt.Errorf("evaluation budget exceeded (%s): the total of all values produced may not exceed %d bytes, one value %d", what, MaxEvalBytes, MaxValueBytes)
}

// charge adds n bytes to the meter and refuses past the budget.
func (m *meter) charge(n int64, what string) error {
	if n > MaxValueBytes {
		return m.errBudget(what + ": value too large")
	}
	m.used += n + valueOverhead
	if m.used > MaxEvalBytes {
		return m.errBudget(what)
	}
	return nil
}

// room refuses a value whose size is known BEFORE it is built.
func (m *meter) room(n int64, what string) error {
	if n > MaxValueBytes || m.used+n > MaxEvalBytes {
		return m.errBudget(what)
	}
	return nil
}

// chargeValue charges the size of v.
func (m *meter) chargeValue(v cty.Value, what string) error {
	n := valueSize(v, MaxValueBytes+1)
	return m.charge(n, what)
}

// valueSize is the payload size of v, counting collections recursively and
// stopping as soon as it passes max.
func valueSize(v cty.Value, max int64) int64 {
	var n int64
	var walk func(cty.Value)
	walk = func(v cty.Value) {
		n += valueOverhead / 8
		if v.IsNull() || !v.IsKnown() {
			return
		}
		t := v.Type()
		switch {
		case t == cty.String:
			n += int64(len(v.AsString()))
		case t == cty.Number || t == cty.Bool:
			n += 8
		case t.IsListType() || t.IsSetType() || t.IsTupleType() || t.IsMapType() || t.IsObjectType():
			for it := v.ElementIterator(); it.Next() && n <= max; {
				k, e := it.Element()
				if t.IsMapType() || t.IsObjectType() {
					n += int64(len(k.AsString()))
				}
				walk(e)
			}
		}
	}
	walk(v)
	return n
}

// metered wraps an expression: whatever it evaluates to is charged.
type metered struct {
	hclsyntax.Expression
	m *meter
	// vars are the traversals of the expression as it was parsed: the
	// dependency walk of the locals reads them, and a walk cannot see through
	// a wrapper.
	vars []hcl.Traversal
}

func (e metered) Variables() []hcl.Traversal { return e.vars }

func (e metered) Value(ctx *hcl.EvalContext) (cty.Value, hcl.Diagnostics) {
	v, diags := e.Expression.Value(ctx)
	// An erroring expression yields an unknown value: charged like any other,
	// the error itself is returned either way.
	if err := e.m.chargeValue(v, "expression"); err != nil {
		// The oversized value is dropped: whoever evaluates next must not
		// build on it.
		return cty.DynamicVal, append(diags, &hcl.Diagnostic{
			Severity: hcl.DiagError, Summary: "Evaluation budget exceeded", Detail: err.Error(),
			Subject: e.Expression.Range().Ptr(),
		})
	}
	return v, diags
}

// meterAST makes every expression that builds a value charge the meter: each
// attribute, template part, collection element, for-expression operand. The
// nodes are collected first and rewritten after, because a wrapper hides the
// node under it from the walk.
func meterAST(body *hclsyntax.Body, m *meter) {
	var nodes []hclsyntax.Node
	hclsyntax.VisitAll(body, func(n hclsyntax.Node) hcl.Diagnostics {
		nodes = append(nodes, n)
		return nil
	})
	// The nodes are in pre-order, so an expression is wrapped before anything
	// under it is: its Variables() is still read from the parsed tree.
	wrap := func(e hclsyntax.Expression) hclsyntax.Expression {
		return metered{Expression: e, m: m, vars: e.Variables()}
	}
	for _, n := range nodes {
		switch n := n.(type) {
		case *hclsyntax.Attribute:
			n.Expr = wrap(n.Expr)
		case *hclsyntax.TemplateExpr:
			for i := range n.Parts {
				n.Parts[i] = wrap(n.Parts[i])
			}
		case *hclsyntax.TemplateJoinExpr:
			n.Tuple = wrap(n.Tuple)
		case *hclsyntax.ForExpr:
			n.CollExpr = wrap(n.CollExpr)
			if n.KeyExpr != nil {
				n.KeyExpr = wrap(n.KeyExpr)
			}
			n.ValExpr = wrap(n.ValExpr)
		case *hclsyntax.ObjectConsExpr:
			for i := range n.Items {
				n.Items[i].ValueExpr = wrap(n.Items[i].ValueExpr)
			}
		case *hclsyntax.TupleConsExpr:
			for i := range n.Exprs {
				n.Exprs[i] = wrap(n.Exprs[i])
			}
		}
	}
}

// guarded returns the function table with every function refused its
// pathological arguments before it allocates, and its result charged.
func guarded(m *meter) map[string]function.Function {
	t := Functions()
	for name, f := range t {
		t[name] = guard(name, f, m)
	}
	return t
}

func guard(name string, f function.Function, m *meter) function.Function {
	return function.New(&function.Spec{
		Params:   f.Params(),
		VarParam: f.VarParam(),
		Type: func(args []cty.Value) (cty.Type, error) {
			return f.ReturnTypeForValues(args)
		},
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			if err := precheck(name, args, m); err != nil {
				return cty.NilVal, err
			}
			v, err := f.Call(args)
			if err != nil {
				return cty.NilVal, err
			}
			if err := m.chargeValue(v, name+"()"); err != nil {
				return cty.NilVal, err
			}
			return v, nil
		},
	})
}

// precheck bounds the output of the functions whose result is far larger than
// their arguments, from the arguments alone.
func precheck(name string, args []cty.Value, m *meter) error {
	size := func(v cty.Value) int64 { return valueSize(v, MaxValueBytes+1) }
	// A missing, unknown or non-string argument reads as "" (and a non-number
	// as 0): the function then fails on its own type check, or is cheap.
	str := func(i int) string {
		if i < len(args) && args[i].IsKnown() && !args[i].IsNull() && args[i].Type() == cty.String {
			return args[i].AsString()
		}
		return ""
	}
	switch name {
	case "format", "formatlist":
		spec := str(0)
		width, err := formatWidths(spec)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		est := int64(len(spec)) + width
		for _, a := range args[1:] {
			est += size(a)
		}
		if name == "formatlist" {
			var longest int64 = 1
			for _, a := range args[1:] {
				if a.IsKnown() && !a.IsNull() && a.CanIterateElements() {
					if l := int64(a.LengthInt()); l > longest {
						longest = l
					}
				}
			}
			est *= longest
		}
		return m.room(est, name+"()")
	case "setproduct":
		prod := int64(1)
		for _, a := range args {
			if !a.IsKnown() || a.IsNull() || !a.CanIterateElements() {
				continue
			}
			prod *= int64(a.LengthInt())
			if prod > MaxProduct {
				return fmt.Errorf("setproduct: the product has more than %d elements", MaxProduct)
			}
		}
		return m.room(prod*valueOverhead, "setproduct()")
	case "replace", "regex_replace":
		s, old, nw := str(0), str(1), str(2)
		n := int64(len(s))/int64(max(len(old), 1)) + 1
		return m.room(n*int64(len(nw))+int64(len(s)), name+"()")
	case "indent":
		var n int64
		if args[0].IsKnown() && !args[0].IsNull() && args[0].Type() == cty.Number {
			n, _ = args[0].AsBigFloat().Int64()
		}
		// Clamped first: the product of two unbounded numbers can wrap.
		n = min(max(n, 0), MaxValueBytes+1)
		s := str(1)
		return m.room(n*int64(strings.Count(s, "\n")+1)+int64(len(s)), "indent()")
	case "join":
		sep := str(0)
		est := int64(0)
		for _, a := range args[1:] {
			if a.IsKnown() && !a.IsNull() && a.CanIterateElements() {
				est += int64(len(sep))*int64(a.LengthInt()) + size(a)
			}
		}
		return m.room(est, "join()")
	}
	return nil
}

// formatWidths returns the sum of every width and precision written in a
// format specification, and refuses one above maxFormatWidth. It reads digit
// runs after a '%' up to the verb, which over-counts harmlessly.
func formatWidths(spec string) (int64, error) {
	var total int64
	for i := 0; i < len(spec); i++ {
		if spec[i] != '%' {
			continue
		}
		var run int64
		inRun := false
		for i++; i < len(spec); i++ {
			c := spec[i]
			if c >= '0' && c <= '9' {
				run = run*10 + int64(c-'0')
				inRun = true
				if run > maxFormatWidth {
					return 0, fmt.Errorf("a width or precision above %d", maxFormatWidth)
				}
				continue
			}
			if inRun {
				total += run
				run, inRun = 0, false
			}
			if c == '.' || c == '-' || c == '+' || c == '#' || c == ' ' || c == '[' || c == ']' || c == '*' {
				continue
			}
			break
		}
	}
	return total, nil
}
