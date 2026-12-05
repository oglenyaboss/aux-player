//go:build linux && cgo

package gst

/*
#cgo pkg-config: gstreamer-audio-1.0
#include <gst/audio/audio.h>
#include <stdlib.h>
#include <string.h>

enum { MIX_A = 1, MIX_BRIDGE, MIX_B, MIX_ORDINARY };

typedef struct {
    guint role;
    gchar *uri;
    guint64 trim, source;
} MixInput;

typedef struct AuxMix {
    gatomicrefcount refs;
    GMutex mu;
    guint64 generation;
    gboolean cancelled, finished_a;
    guint next_role;
    gint input_rates[3], ready_rate, committed_rate;
    gchar *uris[3];
    gboolean bound[3];
    guint64 trim, resume;
    GHashTable *starts;
    gulong setup;
    GMutex watch_mu;
    GPtrArray *watches;

    gchar *key;
    MixInput *current;
    GstAudioInfo audio;
    guint64 left, frames, origin, end_ns, base, start;
    gboolean exact_segment, notify, invalid;
    GstEvent *after;
} AuxMix;

typedef struct { GWeakRef target; gulong id; } MixWatch;

static void mix_watch_free(gpointer data) {
    MixWatch *w = data;
    GObject *obj = g_weak_ref_get(&w->target);
    if (obj) {
        if (GST_IS_PAD(obj)) gst_pad_remove_probe(GST_PAD(obj), w->id);
        else g_signal_handler_disconnect(obj, w->id);
        g_object_unref(obj);
    }
    g_weak_ref_clear(&w->target);
    g_free(w);
}

static void mix_input_free(gpointer data) {
    MixInput *input = data;
    g_free(input->uri);
    g_free(input);
}

AuxMix *aux_mix_new(guint64 generation, const gchar *uri) {
    AuxMix *m = g_new0(AuxMix, 1);
    g_atomic_ref_count_init(&m->refs);
    g_mutex_init(&m->mu);
    g_mutex_init(&m->watch_mu);
    m->watches = g_ptr_array_new_with_free_func(mix_watch_free);
    m->generation = generation;
    m->uris[0] = g_strdup(uri);
    m->starts = g_hash_table_new_full(g_str_hash, g_str_equal, g_free, mix_input_free);
    return m;
}

static AuxMix *mix_ref(AuxMix *m) {
    g_atomic_ref_count_inc(&m->refs);
    return m;
}

void aux_mix_unref(gpointer data) {
    AuxMix *m = data;
    if (!g_atomic_ref_count_dec(&m->refs)) return;
    for (guint i = 0; i < G_N_ELEMENTS(m->uris); i++) g_free(m->uris[i]);
    g_hash_table_unref(m->starts);
    g_clear_pointer(&m->current, mix_input_free);
    g_clear_pointer(&m->after, gst_event_unref);
    g_free(m->key);
    g_mutex_clear(&m->mu);
    g_mutex_clear(&m->watch_mu);
    g_free(m);
}

static void mix_closure_unref(gpointer data, GClosure *closure) { aux_mix_unref(data); }

void aux_mix_cancel(AuxMix *m) {
    g_mutex_lock(&m->mu);
    m->cancelled = TRUE;
    for (guint i = 0; i < G_N_ELEMENTS(m->uris); i++) g_clear_pointer(&m->uris[i], g_free);
    g_hash_table_remove_all(m->starts);
    g_mutex_unlock(&m->mu);
}

gboolean aux_mix_live(AuxMix *m, guint64 gen) {
    g_mutex_lock(&m->mu);
    gboolean live = !m->cancelled && m->generation == gen;
    g_mutex_unlock(&m->mu);
    return live;
}

gboolean aux_mix_stage(AuxMix *m, guint64 gen, const gchar *bridge, const gchar *b,
                       gint rate, guint64 trim, guint64 source) {
    if (!gst_uri_is_valid(bridge) || !gst_uri_is_valid(b)) return FALSE;
    g_mutex_lock(&m->mu);
    gboolean ok = !m->cancelled && m->generation == gen && !m->finished_a && !m->uris[1] &&
        m->ready_rate == rate && m->input_rates[0] == rate &&
        strcmp(m->uris[0], bridge) && strcmp(m->uris[0], b) && strcmp(bridge, b);
    if (ok) {
        m->uris[1] = g_strdup(bridge);
        m->uris[2] = g_strdup(b);
        m->committed_rate = rate;
        m->trim = trim;
        m->resume = source;
        m->next_role = MIX_BRIDGE;
    }
    g_mutex_unlock(&m->mu);
    return ok;
}

gchar *aux_mix_next(AuxMix *m) {
    g_mutex_lock(&m->mu);
    m->finished_a = TRUE;
    gchar *uri = NULL;
    if (!m->cancelled && (m->next_role == MIX_BRIDGE || m->next_role == MIX_B))
        uri = g_strdup(m->uris[m->next_role++ - 1]);
    g_mutex_unlock(&m->mu);
    return uri;
}

static gchar *mix_key(GstEvent *ev) {
    guint group;
    const gchar *id = NULL;
    gst_event_parse_stream_start(ev, &id);
    if (!id || !gst_event_parse_group_id(ev, &group)) return NULL;
    return g_strdup_printf("%u:%s", group, id);
}

static const gchar *factory_name(GstObject *obj) {
    GstElementFactory *f = GST_IS_ELEMENT(obj) ? gst_element_get_factory(GST_ELEMENT(obj)) : NULL;
    return f ? gst_plugin_feature_get_name(f) : "";
}

static GstObject *input_bin(GstElement *parser) {
    GstObject *obj = gst_object_get_parent(GST_OBJECT(parser));
    while (obj && strcmp(factory_name(obj), "urisourcebin")) {
        GstObject *parent = gst_object_get_parent(obj);
        gst_object_unref(obj);
        obj = parent;
    }
    return obj;
}

static gint select_parser(GstElement *parsebin, GstPad *pad, GstCaps *caps,
                          GstElementFactory *factory, gpointer data) {
    if (strcmp(gst_plugin_feature_get_name(factory), "aacparse")) return 0;
    AuxMix *m = data;
    GstObject *obj = input_bin(parsebin);
    if (!obj) return 0;
    gchar *uri = NULL;
    g_object_get(obj, "uri", &uri, NULL);
    gst_object_unref(obj);
    g_mutex_lock(&m->mu);
    gboolean marked = uri && !m->cancelled &&
        ((!m->bound[0] && !g_strcmp0(uri, m->uris[0])) || (!m->bound[2] && !g_strcmp0(uri, m->uris[2])));
    g_mutex_unlock(&m->mu);
    g_free(uri);
    return marked ? 2 : 0;
}

typedef struct { AuxMix *mix; gchar *key; guint role; } MixPad;

static void mix_pad_free(gpointer data) {
    MixPad *p = data;
    aux_mix_unref(p->mix);
    g_free(p->key);
    g_free(p);
}

static gint aac_lc_rate(GstCaps *caps) {
    if (!gst_caps_is_fixed(caps)) return 0;
    const GstStructure *s = gst_caps_get_structure(caps, 0);
    gint rate, channels;
    if (!gst_structure_has_name(s, "audio/mpeg") || !gst_structure_get_int(s, "rate", &rate) ||
        !gst_structure_get_int(s, "channels", &channels) || channels != 2) return 0;
    const GValue *codec = gst_structure_get_value(s, "codec_data");
    guint8 first;
    if (!codec || !GST_VALUE_HOLDS_BUFFER(codec) ||
        gst_buffer_extract(gst_value_get_buffer(codec), 0, &first, 1) != 1 || first >> 3 != 2) return 0;
    return rate;
}

static GstPadProbeReturn bind_input(GstPad *pad, GstPadProbeInfo *info, gpointer data) {
    MixPad *p = data;
    AuxMix *m = p->mix;
    GstEvent *ev = GST_PAD_PROBE_INFO_EVENT(info);
    if (GST_EVENT_TYPE(ev) == GST_EVENT_CAPS && p->role >= MIX_A && p->role <= MIX_B) {
        GstCaps *caps;
        gst_event_parse_caps(ev, &caps);
        gint rate;
        if (p->role == MIX_BRIDGE) {
            GstAudioInfo ai;
            rate = gst_audio_info_from_caps(&ai, caps) && ai.channels == 2 &&
                GST_AUDIO_INFO_FORMAT(&ai) == GST_AUDIO_FORMAT_S16LE &&
                GST_AUDIO_INFO_LAYOUT(&ai) == GST_AUDIO_LAYOUT_INTERLEAVED ? ai.rate : 0;
        } else rate = aac_lc_rate(caps);
        g_mutex_lock(&m->mu);
        m->input_rates[p->role-1] = rate;
        g_mutex_unlock(&m->mu);
    }
    if (GST_EVENT_TYPE(ev) != GST_EVENT_STREAM_START) return GST_PAD_PROBE_OK;
    gchar *key = mix_key(ev);
    if (!key || !g_strcmp0(key, p->key)) { g_free(key); return GST_PAD_PROBE_OK; }
    g_free(p->key);
    p->key = key;
    GstElement *src = gst_pad_get_parent_element(pad);
    gchar *uri = NULL;
    if (src) { g_object_get(src, "uri", &uri, NULL); gst_object_unref(src); }
    g_mutex_lock(&m->mu);
    if (uri && !m->cancelled && !g_hash_table_contains(m->starts, key) && g_hash_table_size(m->starts) < 8) {
        MixInput *input = g_new0(MixInput, 1);
        input->role = MIX_ORDINARY;
        for (guint i = 0; i < G_N_ELEMENTS(m->uris); i++) {
            if (!m->bound[i] && !g_strcmp0(m->uris[i], uri)) {
                m->bound[i] = TRUE;
                input->role = i + 1;
                break;
            }
        }
        p->role = input->role;
        if (input->role == MIX_A) input->trim = 2112;
        if (input->role == MIX_B) { input->trim = m->trim; input->source = m->resume; }
        if (input->role == MIX_ORDINARY) input->uri = g_steal_pointer(&uri);
        g_hash_table_insert(m->starts, g_strdup(key), input);
    }
    g_mutex_unlock(&m->mu);
    g_free(uri);
    return GST_PAD_PROBE_OK;
}

static MixWatch *new_watch_locked(AuxMix *m, GObject *obj) {
    if (!m->watches) return NULL;
    for (guint i = m->watches->len; i > 0; i--) {
        MixWatch *w = g_ptr_array_index(m->watches, i-1);
        GObject *target = g_weak_ref_get(&w->target);
        if (!target) { g_ptr_array_remove_index_fast(m->watches, i-1); continue; }
        gboolean same = target == obj;
        g_object_unref(target);
        if (same) return NULL;
    }
    MixWatch *w = g_new0(MixWatch, 1);
    g_weak_ref_init(&w->target, obj);
    g_ptr_array_add(m->watches, w);
    return w;
}

static void observe_pad(GstElement *src, GstPad *pad, gpointer data) {
    AuxMix *m = data;
    g_mutex_lock(&m->watch_mu);
    MixWatch *w = new_watch_locked(m, G_OBJECT(pad));
    if (w) {
        MixPad *p = g_new0(MixPad, 1);
        p->mix = mix_ref(m);
        w->id = gst_pad_add_probe(pad, GST_PAD_PROBE_TYPE_EVENT_DOWNSTREAM, bind_input, p, mix_pad_free);
    }
    g_mutex_unlock(&m->watch_mu);
}

static void watch_input(GstElement *e, const gchar *signal, GCallback fn, AuxMix *m) {
    g_mutex_lock(&m->watch_mu);
    MixWatch *w = new_watch_locked(m, G_OBJECT(e));
    if (w) w->id = g_signal_connect_data(e, signal, fn, mix_ref(m), mix_closure_unref, 0);
    g_mutex_unlock(&m->watch_mu);
}

static void mix_element_setup(GstElement *playbin, GstElement *e, gpointer data) {
    const gchar *name = factory_name(GST_OBJECT(e));
    if (!strcmp(name, "urisourcebin")) watch_input(e, "pad-added", G_CALLBACK(observe_pad), data);
    if (!strcmp(name, "parsebin")) {
        GstObject *src = input_bin(e);
        if (src) {
            watch_input(GST_ELEMENT(src), "pad-added", G_CALLBACK(observe_pad), data);
            gst_object_unref(src);
            watch_input(e, "autoplug-select", G_CALLBACK(select_parser), data);
        }
    }
}

extern gboolean aux_uri_is_whole_track(const gchar *uri);

static void mix_stream_start(AuxMix *m, GstEvent *ev) {
    gchar *key = mix_key(ev);
    if (key && !g_strcmp0(m->key, key)) { g_free(key); return; }
    g_free(m->key);
    m->key = key;
    g_clear_pointer(&m->current, mix_input_free);
    g_mutex_lock(&m->mu);
    gpointer old_key = NULL, input = NULL;
    if (key && g_hash_table_steal_extended(m->starts, key, &old_key, &input)) {
        m->current = input;
        g_free(old_key);
    }
    m->ready_rate = 0;
    g_mutex_unlock(&m->mu);
    m->exact_segment = FALSE;
    m->left = m->current ? m->current->trim : 0;
    m->notify = m->current && m->current->role != MIX_A;
}

static void mix_format_error(AuxMix *m, GstPad *pad) {
    if (m->invalid) return;
    m->invalid = TRUE;
    m->notify = FALSE;
    GstElement *filter = gst_pad_get_parent_element(pad);
    if (filter) {
        GST_ELEMENT_ERROR(filter, STREAM, FORMAT, ("Unexpected audio format or stream identity in committed transition"), (NULL));
        gst_object_unref(filter);
    }
}

static void mix_segment(AuxMix *m, GstPad *pad, GstPadProbeInfo *info) {
    GstEvent *ev = GST_PAD_PROBE_INFO_EVENT(info);
    GstSegment seg;
    gst_event_copy_segment(ev, &seg);
    GstCaps *caps = gst_pad_get_current_caps(pad);
    gboolean audio = caps && gst_audio_info_from_caps(&m->audio, caps);
    if (caps) gst_caps_unref(caps);
    if (!audio || seg.format != GST_FORMAT_TIME || !m->current) {
        g_mutex_lock(&m->mu);
        gboolean committed = m->committed_rate != 0;
        g_mutex_unlock(&m->mu);
        if (committed) mix_format_error(m, pad);
        return;
    }
    gint rate = m->audio.rate;
    GstAudioFormat fmt = GST_AUDIO_INFO_FORMAT(&m->audio);
    gboolean stereo = m->audio.channels == 2 && (rate == 44100 || rate == 48000) &&
        GST_AUDIO_INFO_LAYOUT(&m->audio) == GST_AUDIO_LAYOUT_INTERLEAVED &&
        (fmt == GST_AUDIO_FORMAT_S16LE || fmt == GST_AUDIO_FORMAT_F32LE);
    g_mutex_lock(&m->mu);
    guint role = m->current->role;
    m->exact_segment = role != MIX_ORDINARY && stereo && rate == m->input_rates[role-1] &&
        (role == MIX_A || rate == m->committed_rate) && seg.rate == 1.0 && seg.applied_rate == 1.0 && seg.start == 0;
    if (m->current->role == MIX_A) m->ready_rate = m->exact_segment ? rate : 0;
    g_mutex_unlock(&m->mu);
    if (m->exact_segment) {
        m->origin = m->frames;
        seg.start = seg.time = seg.position = 0;
        seg.stop = GST_CLOCK_TIME_NONE;
        seg.base = gst_util_uint64_scale(m->origin, GST_SECOND, rate);
        if (m->current->role == MIX_BRIDGE) m->current->source = m->origin;
    } else {
        gboolean ordinary = m->current->role == MIX_ORDINARY;
        if (!ordinary && role != MIX_A) { mix_format_error(m, pad); return; }
        seg.base = m->end_ns;
        if (m->current->role == MIX_A || (ordinary && aux_uri_is_whole_track(m->current->uri)))
            seg.start += gst_util_uint64_scale(2112, GST_SECOND, rate);
        seg.position = MAX(seg.position, seg.start);
    }
    m->base = seg.base;
    m->start = seg.start;
    GstEvent *next = gst_event_new_segment(&seg);
    gst_event_set_seqnum(next, gst_event_get_seqnum(ev));
    gst_event_unref(ev);
    GST_PAD_PROBE_INFO_DATA(info) = next;
}

static GstPadProbeReturn mix_buffer(AuxMix *m, GstPadProbeInfo *info) {
    GstBuffer *buf = GST_PAD_PROBE_INFO_BUFFER(info);
    if (m->invalid) return GST_PAD_PROBE_DROP;
    if (!m->current) return GST_PAD_PROBE_OK;
    if (m->exact_segment) {
        guint bpf = m->audio.bpf, rate = m->audio.rate;
        gsize size = gst_buffer_get_size(buf);
        if (!bpf || size % bpf) return GST_PAD_PROBE_DROP;
        guint64 n = size / bpf, drop = MIN(n, m->left);
        m->left -= drop;
        if (drop == n) return GST_PAD_PROBE_DROP;
        if (drop) buf = gst_audio_buffer_truncate(buf, bpf, drop, n - drop);
        buf = gst_buffer_make_writable(buf);
        GST_PAD_PROBE_INFO_DATA(info) = buf;
        guint64 before = gst_util_uint64_scale(m->frames, GST_SECOND, rate);
        GST_BUFFER_PTS(buf) = before - m->base;
        GST_BUFFER_DTS(buf) = GST_CLOCK_TIME_NONE;
        GST_BUFFER_OFFSET(buf) = m->frames - m->origin;
        m->frames += n - drop;
        GST_BUFFER_OFFSET_END(buf) = m->frames - m->origin;
        m->end_ns = gst_util_uint64_scale(m->frames, GST_SECOND, rate);
        GST_BUFFER_DURATION(buf) = m->end_ns - before;
    } else {
        if (!GST_BUFFER_PTS_IS_VALID(buf) || !GST_BUFFER_DURATION_IS_VALID(buf)) return GST_PAD_PROBE_OK;
        guint64 end = GST_BUFFER_PTS(buf) + GST_BUFFER_DURATION(buf);
        if (end <= m->start) return GST_PAD_PROBE_OK;
        m->end_ns = m->base + end - m->start;
    }
    if (m->notify) {
        m->notify = FALSE;
        GstStructure *s = gst_structure_new("aux-mix-boundary", "generation", G_TYPE_UINT64, m->generation,
            "role", G_TYPE_UINT, m->current->role, "source", G_TYPE_UINT64, m->current->source,
            "running", G_TYPE_UINT64, m->base, NULL);
        if (m->current->uri) gst_structure_set(s, "uri", G_TYPE_STRING, m->current->uri, NULL);
        GstMessage *msg = gst_message_new_application(NULL, s);
        m->after = gst_event_new_sink_message("aux-mix-boundary", msg);
        gst_message_unref(msg);
        GST_EVENT_TIMESTAMP(m->after) = MAX(m->start, GST_BUFFER_PTS(buf));
    }
    return GST_PAD_PROBE_OK;
}

static GstPadProbeReturn mix_pcm(GstPad *pad, GstPadProbeInfo *info, gpointer data) {
    AuxMix *m = data;
    gboolean buffer = GST_PAD_PROBE_INFO_TYPE(info) & GST_PAD_PROBE_TYPE_BUFFER;
    GstEvent *ev = buffer ? NULL : GST_PAD_PROBE_INFO_EVENT(info);
    if (ev && GST_EVENT_TYPE(ev) == GST_EVENT_FLUSH_START) aux_mix_cancel(m);
    if ((ev && !GST_EVENT_IS_SERIALIZED(ev)) || !aux_mix_live(m, m->generation)) return GST_PAD_PROBE_OK;
    if (m->after) gst_pad_send_event(pad, g_steal_pointer(&m->after));
    if (buffer) return mix_buffer(m, info);
    switch (GST_EVENT_TYPE(ev)) {
    case GST_EVENT_STREAM_START: mix_stream_start(m, ev); break;
    case GST_EVENT_SEGMENT: mix_segment(m, pad, info); break;
    default: break;
    }
    return GST_PAD_PROBE_OK;
}

gulong aux_mix_install(AuxMix *m, GstElement *p, GstPad *pad) {
    m->setup = g_signal_connect_data(p, "element-setup", G_CALLBACK(mix_element_setup),
        mix_ref(m), mix_closure_unref, 0);
    return gst_pad_add_probe(pad, GST_PAD_PROBE_TYPE_EVENT_DOWNSTREAM | GST_PAD_PROBE_TYPE_EVENT_FLUSH |
        GST_PAD_PROBE_TYPE_BUFFER, mix_pcm, mix_ref(m), aux_mix_unref);
}

void aux_mix_disconnect(AuxMix *m, GstElement *p) {
    g_signal_handler_disconnect(p, m->setup);
    g_mutex_lock(&m->watch_mu);
    GPtrArray *watches = g_steal_pointer(&m->watches);
    g_mutex_unlock(&m->watch_mu);
    g_ptr_array_unref(watches);
}
*/
import "C"

import (
	"sync/atomic"
	"time"
)

type AutoMixRole uint8

const (
	AutoMixBridge AutoMixRole = C.MIX_BRIDGE
	AutoMixB      AutoMixRole = C.MIX_B
)

type AutoMixTail struct {
	URI                     string
	Rate                    int
	TrimFrames, SourceFrame int64
}

type AutoMixBoundary struct {
	Generation  uint64
	Role        AutoMixRole
	SourceFrame int64
	RunningTime time.Duration
}

type mixSession struct {
	generation uint64
	position   atomic.Int64
	lastRole   AutoMixRole
}

func (p *Player) AutoMixSupported() bool { return p.mixCapable }

func (p *Player) OnAutoMixBoundary(fn func(AutoMixBoundary)) {
	p.mu.Lock()
	p.onBoundary = fn
	p.mu.Unlock()
}

func (p *Player) AutoMixReadAhead(generation uint64) (time.Duration, bool) {
	s := p.mix.Load()
	if s == nil || generation != s.generation {
		return 0, false
	}
	return time.Duration(s.position.Load()), true
}
