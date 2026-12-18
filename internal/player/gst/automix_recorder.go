//go:build linux && cgo

package gst

/*
#cgo pkg-config: gstreamer-audio-1.0
#include <gst/audio/audio.h>
#include <stdio.h>
#include <stdlib.h>

typedef struct {
    FILE *events, *pcm;
    guint sink_stream, filter_stream;
} SinkRecorder;

static GQuark replay_key(void) { return g_quark_from_static_string("aux-test-replay"); }

static GstPadProbeReturn record_start(GstPad *pad, GstPadProbeInfo *info, gpointer data) {
    GstEvent *ev = GST_PAD_PROBE_INFO_EVENT(info);
    if (GST_EVENT_TYPE(ev) == GST_EVENT_STREAM_START && !gst_mini_object_get_qdata(GST_MINI_OBJECT(ev), replay_key())) {
        if (!g_object_get_data(G_OBJECT(pad), "aux-first-group"))
            g_object_set_data_full(G_OBJECT(pad), "aux-first-group", gst_event_copy(ev), (GDestroyNotify)gst_event_unref);
        SinkRecorder *r = data;
        fprintf(r->events, "start %u %" G_GINT64_FORMAT "\n", ++r->filter_stream, g_get_real_time());
    }
    return GST_PAD_PROBE_OK;
}

static GstPadProbeReturn count_stream(GstPad *pad, GstPadProbeInfo *info, gpointer data) {
    if (GST_EVENT_TYPE(GST_PAD_PROBE_INFO_EVENT(info)) == GST_EVENT_STREAM_START)
        ((SinkRecorder *)data)->sink_stream++;
    return GST_PAD_PROBE_OK;
}

static void record_pcm(GstElement *sink, GstBuffer *buf, GstPad *pad, gpointer data) {
    gint64 at = g_get_real_time();
    SinkRecorder *r = data;
    GstCaps *caps = gst_pad_get_current_caps(pad);
    GstAudioInfo ai;
    GstEvent *ev = gst_pad_get_sticky_event(pad, GST_EVENT_SEGMENT, 0);
    if (caps && ev && gst_audio_info_from_caps(&ai, caps)) {
        const GstSegment *seg;
        GstMapInfo m;
        gst_event_parse_segment(ev, &seg);
        if (gst_buffer_map(buf, &m, GST_MAP_READ)) {
            fprintf(r->events, "pcm %u %s %d %d %zu %" G_GUINT64_FORMAT " %" G_GUINT64_FORMAT
                " %" G_GUINT64_FORMAT " %" G_GUINT64_FORMAT " %" G_GINT64_FORMAT "\n",
                r->sink_stream, GST_AUDIO_INFO_NAME(&ai), ai.rate, ai.bpf, m.size,
                GST_BUFFER_PTS(buf), GST_BUFFER_DURATION(buf), seg->start, seg->base, at);
            fwrite(m.data, 1, m.size, r->pcm);
            gst_buffer_unmap(buf, &m);
        }
    }
    if (caps) gst_caps_unref(caps);
    if (ev) gst_event_unref(ev);
}

static void record_parser(GstElement *p, GstElement *e, gpointer data) {
    GstElementFactory *f = gst_element_get_factory(e);
    const gchar *name = f ? gst_plugin_feature_get_name(f) : "";
    if (strcmp(name, "aacparse") && strcmp(name, "auxaacparse")) return;
    GstObject *obj = gst_object_get_parent(GST_OBJECT(e));
    while (obj) {
        f = GST_IS_ELEMENT(obj) ? gst_element_get_factory(GST_ELEMENT(obj)) : NULL;
        if (f && !strcmp(gst_plugin_feature_get_name(f), "urisourcebin")) {
            gchar *uri = NULL;
            g_object_get(obj, "uri", &uri, NULL);
            if (uri) fprintf(((SinkRecorder *)data)->events, "parser %u %s\n", g_str_hash(uri), name);
            g_free(uri);
            gst_object_unref(obj);
            break;
        }
        GstObject *parent = gst_object_get_parent(obj);
        gst_object_unref(obj);
        obj = parent;
    }
}

static GstBusSyncReply record_post(GstBus *bus, GstMessage *msg, gpointer data) {
    const GstStructure *s = gst_message_get_structure(msg);
    if (s && gst_structure_has_name(s, "aux-mix-boundary") && !gst_mini_object_get_qdata(GST_MINI_OBJECT(msg), replay_key())) {
        if (!g_object_get_data(G_OBJECT(bus), "aux-first-marker"))
            g_object_set_data_full(G_OBJECT(bus), "aux-first-marker", gst_structure_copy(s), (GDestroyNotify)gst_structure_free);
        guint64 generation;
        guint role;
        if (gst_structure_get_uint64(s, "generation", &generation) && gst_structure_get_uint(s, "role", &role))
            fprintf(((SinkRecorder *)data)->events, "post %" G_GUINT64_FORMAT " %u %" G_GINT64_FORMAT "\n",
                generation, role, g_get_real_time());
    }
    return GST_BUS_PASS;
}

static gboolean replay_first_group(GstElement *p) {
    GstElement *filter = NULL;
    g_object_get(p, "audio-filter", &filter, NULL);
    GstPad *pad = gst_element_get_static_pad(filter, "sink");
    GstBus *bus = gst_element_get_bus(p);
    GstEvent *first = g_object_get_data(G_OBJECT(pad), "aux-first-group");
    GstStructure *marker = g_object_get_data(G_OBJECT(bus), "aux-first-marker");
    gboolean ok = first && marker;
    if (ok) {
        GstEvent *ev = gst_event_copy(first);
        gst_mini_object_set_qdata(GST_MINI_OBJECT(ev), replay_key(), GINT_TO_POINTER(1), NULL);
        gst_pad_send_event(pad, ev);
        GstMessage *msg = gst_message_new_application(NULL, gst_structure_copy(marker));
        gst_mini_object_set_qdata(GST_MINI_OBJECT(msg), replay_key(), GINT_TO_POINTER(1), NULL);
        ok = gst_bus_post(bus, msg);
    }
    gst_object_unref(bus);
    gst_object_unref(pad);
    gst_object_unref(filter);
    return ok;
}

static void close_recording(gpointer data) {
    SinkRecorder *r = data;
    if (r->events) fclose(r->events);
    if (r->pcm) fclose(r->pcm);
    g_free(r);
}

typedef struct { SinkRecorder *recorder; guint stream; guint64 end_frame; } HoldPCM;

static GstPadProbeReturn hold_pcm(GstPad *pad, GstPadProbeInfo *info, gpointer data) {
    HoldPCM *g = data;
    return g->recorder->filter_stream == g->stream &&
        (!g->end_frame || GST_BUFFER_OFFSET_END(GST_PAD_PROBE_INFO_BUFFER(info)) == g->end_frame) ?
        GST_PAD_PROBE_OK : GST_PAD_PROBE_PASS;
}

static GstPad *gate_filter(GstElement *p, guint stream, guint64 end_frame, gulong *id) {
    GstElement *filter = NULL;
    g_object_get(p, "audio-filter", &filter, NULL);
    GstPad *pad = gst_element_get_static_pad(filter, "src");
    HoldPCM *g = g_new(HoldPCM, 1);
    g->recorder = g_object_get_data(G_OBJECT(p), "aux-test-recorder");
    g->stream = stream;
    g->end_frame = end_frame;
    *id = gst_pad_add_probe(pad, GST_PAD_PROBE_TYPE_BLOCK | GST_PAD_PROBE_TYPE_BUFFER, hold_pcm, g, g_free);
    gst_object_unref(filter);
    return pad;
}

typedef struct {
    GstElement *playbin, *decoder, *source;
    GAsyncQueue *entered;
    gboolean overlapped;
    guint signal;
    gulong hook;
} FinishGate;

static gboolean lowering_input(GstElement *e) {
    GST_OBJECT_LOCK(e);
    gboolean retiring = GST_STATE_TARGET(e) < GST_STATE_PAUSED;
    GST_OBJECT_UNLOCK(e);
    return retiring;
}

static gboolean finish_during_reset(GSignalInvocationHint *hint, guint n, const GValue *args, gpointer data) {
    FinishGate *g = data;
    if (g_value_get_object(args) != g->playbin) return TRUE;
    g_async_queue_push(g->entered, g);
    gint64 deadline = g_get_monotonic_time() + 3 * G_TIME_SPAN_SECOND;
    while (!lowering_input(g->decoder) && !lowering_input(g->source)) {
        if (g_get_monotonic_time() >= deadline) return TRUE;
        g_thread_yield();
    }
    g_atomic_int_set(&g->overlapped, TRUE);
    return TRUE;
}

static void finish_gate_free(gpointer data) {
    FinishGate *g = data;
    gst_object_unref(g->decoder);
    gst_object_unref(g->source);
    g_async_queue_unref(g->entered);
    g_free(g);
}

static FinishGate *gate_next_finish(GstElement *p) {
    FinishGate *g = g_new0(FinishGate, 1);
    g->playbin = p;
    g->decoder = gst_bin_get_by_name(GST_BIN(p), "uridecodebin3");
    g->source = gst_bin_get_by_interface(GST_BIN(p), GST_TYPE_URI_HANDLER);
    if (!g->decoder || !g->source) {
        gst_clear_object(&g->decoder);
        gst_clear_object(&g->source);
        g_free(g);
        return NULL;
    }
    g->entered = g_async_queue_new();
    g->signal = g_signal_lookup("about-to-finish", G_OBJECT_TYPE(p));
    g->hook = g_signal_add_emission_hook(g->signal, 0, finish_during_reset, g, finish_gate_free);
    return g;
}

static gboolean finish_gate_entered(FinishGate *g) {
    return g_async_queue_timeout_pop(g->entered, 4 * G_TIME_SPAN_SECOND) != NULL;
}

static gboolean finish_gate_overlapped(FinishGate *g) { return g_atomic_int_get(&g->overlapped); }

static void finish_gate_remove(FinishGate *g) { g_signal_remove_emission_hook(g->signal, g->hook); }

static gboolean record_handoffs(GstElement *p, const char *events, const char *pcm) {
    if (!p || g_object_get_data(G_OBJECT(p), "aux-test-recorder")) return FALSE;
    GstElement *sink = NULL, *filter = NULL;
    g_object_get(p, "audio-sink", &sink, "audio-filter", &filter, NULL);
    gboolean sync = FALSE, ok = FALSE;
    if (sink) g_object_get(sink, "sync", &sync, NULL);
    if (sync && filter && g_signal_lookup("handoff", G_OBJECT_TYPE(sink))) {
        SinkRecorder *r = g_new0(SinkRecorder, 1);
        r->events = fopen(events, "w");
        r->pcm = fopen(pcm, "wb");
        if (r->events && r->pcm) {
            GstPad *fp = gst_element_get_static_pad(filter, "sink");
            GstPad *sp = gst_element_get_static_pad(sink, "sink");
            setvbuf(r->events, NULL, _IOLBF, 0);
            setvbuf(r->pcm, NULL, _IONBF, 0);
            gst_pad_add_probe(fp, GST_PAD_PROBE_TYPE_EVENT_DOWNSTREAM, record_start, r, NULL);
            gst_pad_add_probe(sp, GST_PAD_PROBE_TYPE_EVENT_DOWNSTREAM, count_stream, r, NULL);
            g_object_set(sink, "signal-handoffs", TRUE, NULL);
            g_signal_connect(sink, "handoff", G_CALLBACK(record_pcm), r);
            g_signal_connect(p, "element-setup", G_CALLBACK(record_parser), r);
            GstBus *bus = gst_element_get_bus(p);
            gst_bus_set_sync_handler(bus, record_post, r, NULL);
            gst_object_unref(bus);
            g_object_set_data_full(G_OBJECT(p), "aux-test-recorder", r, close_recording);
            gst_object_unref(fp);
            gst_object_unref(sp);
            ok = TRUE;
        } else close_recording(r);
    }
    if (sink) gst_object_unref(sink);
    if (filter) gst_object_unref(filter);
    return ok;
}
*/
import "C"

import "unsafe"

func recordingURI(uri string) uint32 {
	s := C.CString(uri)
	defer C.free(unsafe.Pointer(s))
	return uint32(C.g_str_hash(C.gconstpointer(s)))
}

type finishGate C.FinishGate

func (p *Player) gateNextFinish() *finishGate { return (*finishGate)(C.gate_next_finish(p.pipeline)) }
func (g *finishGate) waitForFinish() bool     { return C.finish_gate_entered((*C.FinishGate)(g)) != 0 }
func (g *finishGate) overlappedReset() bool   { return C.finish_gate_overlapped((*C.FinishGate)(g)) != 0 }
func (g *finishGate) close()                  { C.finish_gate_remove((*C.FinishGate)(g)) }

func (p *Player) replayFirstGroup() bool { return C.replay_first_group(p.pipeline) != 0 }

type pcmGate struct {
	pad *C.GstPad
	id  C.gulong
}

func (p *Player) holdRecordedStream(stream C.guint, endFrame C.guint64) pcmGate {
	var id C.gulong
	pad := C.gate_filter(p.pipeline, stream, endFrame, &id)
	return pcmGate{pad, id}
}

func (g pcmGate) blocked() bool { return C.gst_pad_is_blocking(g.pad) != 0 }

func (g pcmGate) release() {
	C.gst_pad_remove_probe(g.pad, g.id)
	C.gst_object_unref(C.gpointer(g.pad))
}

func (p *Player) RecordTestHandoffs(events, pcm string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, b := C.CString(events), C.CString(pcm)
	defer C.free(unsafe.Pointer(e))
	defer C.free(unsafe.Pointer(b))
	return C.record_handoffs(p.pipeline, e, b) != 0
}
