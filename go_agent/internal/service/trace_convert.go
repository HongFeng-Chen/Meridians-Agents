package service

// 链路追踪领域模型 ↔ trace.v1 协议转换。

import (
	"fmt"
	"time"

	tracev1 "go_agent/api/trace/v1"
	"go_agent/internal/pkg/trace"

	"google.golang.org/protobuf/types/known/structpb"
)

// toProtoTrace 把内存存储里的 trace 转成协议消息。
func toProtoTrace(t *trace.Trace) *tracev1.Trace {
	if t == nil {
		return nil
	}
	out := &tracev1.Trace{
		TraceId:  t.TraceID,
		Name:     t.Name,
		TaskId:   t.TaskID,
		AgentKey: t.Agent,
		Start:    formatTraceTime(t.Start),
		End:      formatTraceTime(t.End),
		HasError: t.Error,
		Running:  t.Running,
		Spans:    make([]*tracev1.TraceSpan, 0, len(t.Spans)),
	}
	for i := range t.Spans {
		out.Spans = append(out.Spans, toProtoSpan(&t.Spans[i]))
	}
	return out
}

// toProtoSpan 单条 span：时间保留纳秒精度（前端按 start 排序建树），
// attrs 用 Struct 承载动态键值，输出仍是扁平 JSON 对象。
func toProtoSpan(s *trace.Span) *tracev1.TraceSpan {
	if s == nil {
		return nil
	}
	return &tracev1.TraceSpan{
		TraceId:    s.TraceID,
		SpanId:     s.SpanID,
		ParentId:   s.ParentID,
		Name:       s.Name,
		Kind:       s.Kind,
		Start:      formatTraceTime(s.Start),
		End:        formatTraceTime(s.End),
		DurationMs: s.DurationMS,
		Status:     s.Status,
		Error:      s.Error,
		Attrs:      toProtoAttrs(s.Attrs),
	}
}

// toTraceStats 把 Store.Stats() 的 map 转成结构化统计。
func toTraceStats(m map[string]any) *tracev1.TraceStats {
	if len(m) == 0 {
		return nil
	}
	return &tracev1.TraceStats{
		Enabled:  anyBool(m["enabled"]),
		Traces:   int32(anyInt(m["traces"])),
		Capacity: int32(anyInt(m["capacity"])),
		Errors:   int32(anyInt(m["errors"])),
	}
}

// formatTraceTime 与 encoding/json 序列化 time.Time 的格式保持一致（RFC3339Nano），
// 零值返回空串以免出现 0001-01-01。
func formatTraceTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339Nano)
}

// toProtoAttrs span 属性 → google.protobuf.Struct；空属性返回 nil（JSON 里省略）。
func toProtoAttrs(attrs map[string]any) *structpb.Struct {
	if len(attrs) == 0 {
		return nil
	}
	return attrsToStruct(attrs)
}

func attrsToStruct(attrs map[string]any) *structpb.Struct {
	fields := make(map[string]*structpb.Value, len(attrs))
	for k, v := range attrs {
		fields[k] = toProtoValue(v)
	}
	return &structpb.Struct{Fields: fields}
}

// toProtoValue 把 OpenTelemetry 属性值（string / bool / int64 / float64 / 切片 / map）
// 转成 Struct 的 Value；无法识别的类型退化为字符串，保证接口永远可序列化。
func toProtoValue(v any) *structpb.Value {
	switch x := v.(type) {
	case nil:
		return structpb.NewNullValue()
	case bool:
		return structpb.NewBoolValue(x)
	case string:
		return structpb.NewStringValue(x)
	case int:
		return structpb.NewNumberValue(float64(x))
	case int32:
		return structpb.NewNumberValue(float64(x))
	case int64:
		return structpb.NewNumberValue(float64(x))
	case uint:
		return structpb.NewNumberValue(float64(x))
	case uint64:
		return structpb.NewNumberValue(float64(x))
	case float32:
		return structpb.NewNumberValue(float64(x))
	case float64:
		return structpb.NewNumberValue(x)
	case []string:
		values := make([]*structpb.Value, len(x))
		for i, s := range x {
			values[i] = structpb.NewStringValue(s)
		}
		return structpb.NewListValue(&structpb.ListValue{Values: values})
	case []int64:
		values := make([]*structpb.Value, len(x))
		for i, n := range x {
			values[i] = structpb.NewNumberValue(float64(n))
		}
		return structpb.NewListValue(&structpb.ListValue{Values: values})
	case []float64:
		values := make([]*structpb.Value, len(x))
		for i, n := range x {
			values[i] = structpb.NewNumberValue(n)
		}
		return structpb.NewListValue(&structpb.ListValue{Values: values})
	case []any:
		values := make([]*structpb.Value, len(x))
		for i, item := range x {
			values[i] = toProtoValue(item)
		}
		return structpb.NewListValue(&structpb.ListValue{Values: values})
	case map[string]any:
		return structpb.NewStructValue(attrsToStruct(x))
	default:
		return structpb.NewStringValue(fmt.Sprint(x))
	}
}
