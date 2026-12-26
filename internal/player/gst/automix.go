//go:build linux && cgo

package gst

/*
#cgo pkg-config: gstreamer-audio-1.0
#include <gst/audio/audio.h>
#include <stdlib.h>
#include <string.h>

enum { MIX_A = 1, MIX_BRIDGE, MIX_B, MIX_ORDINARY, MIX_WHOLE };
enum { MIX_MAX_STARTS = 8 };

typedef struct {
    gatomicrefcount refs;
    guint role;
    gchar *uri;
    guint64 epoch, parent, id, trim, source, order;
    gint rate, input_rate, ready_rate;
    gboolean receiving, exposed;
} MixInput;

typedef struct AuxMix {
    gatomicrefcount refs;
    GMutex mu;
    GCond switched;
    GWeakRef source;
    guint switching;
    guint64 issued, drained;
    guint64 epoch, owner, selected, audible, audible_base, presented;
    gboolean cancelled, resetting;
    GstMessageType terminal;
    MixInput *dispatch, *whole, *tail, *bridge;
    gchar *ordinary;
    GHashTable *starts;
    gulong setup, source_setup, messages;
    GMutex watch_mu;
    GPtrArray *watches;

    gchar *key;
    MixInput *current;
    GstAudioInfo audio;
    gint timeline_rate;
    guint64 left, frames, origin, rate_base, end_ns, base, start;
    gboolean exact_segment, notify, invalid;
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

static MixInput *mix_input(guint role, guint64 parent, guint64 id, const gchar *uri,
                           gint rate, guint64 trim, guint64 source) {
    MixInput *i = g_new0(MixInput, 1);
    g_atomic_ref_count_init(&i->refs);
    i->role = role;
    i->parent = parent;
    i->id = id;
    i->uri = g_strdup(uri);
    i->rate = rate;
    i->trim = trim;
    i->source = source;
    return i;
}

static MixInput *input_ref(MixInput *i) {
    g_atomic_ref_count_inc(&i->refs);
    return i;
}

static void input_unref(gpointer data) {
    MixInput *i = data;
    if (!g_atomic_ref_count_dec(&i->refs)) return;
    g_free(i->uri);
    g_free(i);
}

static void mix_dispatch(AuxMix *m, MixInput *i) {
    g_clear_pointer(&m->dispatch, input_unref);
    m->dispatch = i;
    if (i) {
        i->epoch = m->epoch;
        i->order = ++m->issued;
    }
}

AuxMix *aux_mix_new(guint64 generation, const gchar *uri) {
    AuxMix *m = g_new0(AuxMix, 1);
    g_atomic_ref_count_init(&m->refs);
    g_mutex_init(&m->mu);
    g_cond_init(&m->switched);
    g_weak_ref_init(&m->source, NULL);
    g_mutex_init(&m->watch_mu);
    m->watches = g_ptr_array_new_with_free_func(mix_watch_free);
    m->epoch = m->owner = generation;
    if (generation) {
        guint64 trim = 2112;
        const gchar* p = uri ? strstr(uri, "seek_trim=") : NULL;
        if (p) {
            guint64 v = g_ascii_strtoull(p + strlen("seek_trim="), NULL, 10);
            if (v) trim = v;
        }
        mix_dispatch(m, mix_input(MIX_A, generation, generation, uri, 0, trim, 0));
        m->starts = g_hash_table_new_full(g_str_hash, g_str_equal, g_free, input_unref);
    } else mix_dispatch(m, mix_input(MIX_ORDINARY, 0, 0, uri, 0, 0, 0));
    return m;
}

gboolean aux_mix_exact(AuxMix *m) { return m->epoch != 0; }

static AuxMix *mix_ref(AuxMix *m) {
    g_atomic_ref_count_inc(&m->refs);
    return m;
}

void aux_mix_unref(gpointer data) {
    AuxMix *m = data;
    if (!g_atomic_ref_count_dec(&m->refs)) return;
    g_clear_pointer(&m->dispatch, input_unref);
    g_clear_pointer(&m->whole, input_unref);
    g_clear_pointer(&m->tail, input_unref);
    g_clear_pointer(&m->bridge, input_unref);
    g_free(m->ordinary);
    g_clear_pointer(&m->starts, g_hash_table_unref);
    g_clear_pointer(&m->current, input_unref);
    g_free(m->key);
    g_mutex_clear(&m->mu);
    g_cond_clear(&m->switched);
    g_weak_ref_clear(&m->source);
    g_mutex_clear(&m->watch_mu);
    g_free(m);
}

static void mix_closure_unref(gpointer data, GClosure *closure) { aux_mix_unref(data); }

gboolean aux_mix_cancel(AuxMix *m, guint64 owner) {
    g_mutex_lock(&m->mu);
    gboolean ok = !owner || (m->owner == owner && (!m->cancelled || m->terminal == GST_MESSAGE_ERROR));
    if (ok) {
        m->cancelled = TRUE;
        g_clear_pointer(&m->whole, input_unref);
        g_clear_pointer(&m->tail, input_unref);
        g_clear_pointer(&m->bridge, input_unref);
        g_clear_pointer(&m->ordinary, g_free);
        g_cond_broadcast(&m->switched);
    }
    g_mutex_unlock(&m->mu);
    return ok;
}

void aux_mix_quiesce(AuxMix *m) {
    g_mutex_lock(&m->mu);
    while (m->switching) g_cond_wait(&m->switched, &m->mu);
    g_mutex_unlock(&m->mu);
}

static MixInput *source_input(AuxMix *m, GstObject *src);

static void finish_source_setup(AuxMix *m, GstElement *src, GstPad *out) {
    MixInput *i = source_input(m, GST_OBJECT(src));
    if (!i) return;
    g_mutex_lock(&m->mu);
    gboolean incomplete = i->receiving && !i->exposed && !m->terminal;
    g_mutex_unlock(&m->mu);
    if (incomplete) {
        GstPad *peer = gst_pad_get_peer(out);
        if (peer) {
            gst_pad_send_event(peer, gst_event_new_eos());
            gst_object_unref(peer);
            g_mutex_lock(&m->mu);
            gint64 deadline = g_get_monotonic_time() + G_TIME_SPAN_SECOND;
            while (!i->exposed && !m->terminal && g_cond_wait_until(&m->switched, &m->mu, deadline)) {}
            g_mutex_unlock(&m->mu);
        }
    }
    input_unref(i);
}

void aux_mix_reset(AuxMix *m, GstElement *pipeline, GstState state) {
    g_mutex_lock(&m->mu);
    m->resetting = TRUE;
    g_mutex_unlock(&m->mu);
    aux_mix_quiesce(m);
    GstElement *src = g_weak_ref_get(&m->source);
    if (src) {
        gst_element_set_locked_state(src, TRUE);
        GstPad *out = gst_element_get_static_pad(src, "src");
        if (out) {
            finish_source_setup(m, src, out);
            gst_pad_push_event(out, gst_event_new_flush_start());
            gst_object_unref(out);
        }
        gst_element_set_state(src, GST_STATE_NULL);
    }
    gst_element_set_state(pipeline, state);
    if (src) {
        gst_element_set_locked_state(src, FALSE);
        gst_object_unref(src);
    }
}

gboolean aux_mix_live(AuxMix *m) {
    g_mutex_lock(&m->mu);
    gboolean live = !m->cancelled;
    g_mutex_unlock(&m->mu);
    return live;
}

static gboolean mix_open_slot(AuxMix *m, guint64 parent) {
    return parent && !m->cancelled && m->owner == parent && m->dispatch &&
        m->dispatch->id == parent && !m->bridge && !m->selected;
}

gboolean aux_mix_register(AuxMix *m, gboolean whole, guint64 parent, guint64 id,
                          const gchar *uri, gint rate, guint64 trim, guint64 source) {
    if (!gst_uri_is_valid(uri)) return FALSE;
    g_mutex_lock(&m->mu);
    MixInput **slot = whole ? &m->whole : &m->tail;
    MixInput *other = whole ? m->tail : m->whole;
    gboolean ok = mix_open_slot(m, parent) && g_hash_table_size(m->starts) <= MIX_MAX_STARTS - 2 &&
        strcmp(m->dispatch->uri, uri) &&
        (!*slot || strcmp((*slot)->uri, uri)) && (!other || strcmp(other->uri, uri));
    if (ok) {
        g_clear_pointer(slot, input_unref);
        *slot = mix_input(whole ? MIX_WHOLE : MIX_B, parent, id, uri, rate, trim, source);
        if (whole) g_clear_pointer(&m->ordinary, g_free);
    }
    g_mutex_unlock(&m->mu);
    return ok;
}

gboolean aux_mix_withdraw(AuxMix *m, guint64 parent, guint64 id, const gchar *fallback) {
    g_mutex_lock(&m->mu);
    gboolean ok = mix_open_slot(m, parent);
    if (ok && m->whole && m->whole->id == id) {
        g_clear_pointer(&m->whole, input_unref);
        g_free(m->ordinary);
        m->ordinary = g_strdup(fallback);
    } else if (ok && m->tail && m->tail->id == id) g_clear_pointer(&m->tail, input_unref);
    else ok = FALSE;
    g_mutex_unlock(&m->mu);
    return ok;
}

gboolean aux_mix_withdraw_next_uri(AuxMix *m, const gchar *uri) {
    if (!m || !uri) return TRUE;
    g_mutex_lock(&m->mu);
    gboolean taken = (m->dispatch && m->dispatch->uri && !strcmp(m->dispatch->uri, uri)) ||
        (m->current && m->current->uri && !strcmp(m->current->uri, uri)) ||
        (m->whole && m->whole->uri && !strcmp(m->whole->uri, uri)) ||
        (m->tail && m->tail->uri && !strcmp(m->tail->uri, uri)) ||
        (m->bridge && m->bridge->uri && !strcmp(m->bridge->uri, uri));
    if (!taken && m->ordinary && !strcmp(m->ordinary, uri))
        g_clear_pointer(&m->ordinary, g_free);
    g_mutex_unlock(&m->mu);
    return !taken;
}

void aux_mix_set_next(AuxMix *m, const gchar *uri) {
    g_mutex_lock(&m->mu);
    g_clear_pointer(&m->whole, input_unref);
    g_free(m->ordinary);
    m->ordinary = g_strdup(uri);
    g_mutex_unlock(&m->mu);
}

gboolean aux_mix_stage(AuxMix *m, guint64 parent, const gchar *bridge, guint64 child,
                       const gchar *uri, gint rate, guint64 trim, guint64 source) {
    if (!gst_uri_is_valid(bridge) || !gst_uri_is_valid(uri)) return FALSE;
    g_mutex_lock(&m->mu);
    MixInput *t = m->tail;
    gboolean ok = mix_open_slot(m, parent) && g_hash_table_size(m->starts) <= MIX_MAX_STARTS - 2 &&
        m->dispatch->ready_rate == rate &&
        m->dispatch->input_rate == rate && strcmp(m->dispatch->uri, bridge) &&
        strcmp(m->dispatch->uri, uri) && strcmp(bridge, uri) &&
        (!m->whole || (strcmp(m->whole->uri, bridge) && strcmp(m->whole->uri, uri))) &&
        (child ? (t && t->id == child && !strcmp(t->uri, uri) && t->rate == rate &&
                  t->trim == trim && t->source == source) : (!t || strcmp(t->uri, uri)));
    if (ok) {
        g_clear_pointer(&m->ordinary, g_free);
        g_clear_pointer(&m->whole, input_unref);
        m->bridge = mix_input(MIX_BRIDGE, parent, 0, bridge, rate, 0, 0);
        if (!child) {
            g_clear_pointer(&m->tail, input_unref);
            m->tail = mix_input(MIX_B, parent, 0, uri, rate, trim, source);
        }
        m->selected = child;
    }
    g_mutex_unlock(&m->mu);
    return ok;
}

gchar *aux_mix_next(AuxMix *m, gboolean *mixed) {
    g_mutex_lock(&m->mu);
    gchar *uri = NULL;
    *mixed = !m->cancelled;
    if (*mixed) {
        MixInput *next = NULL;
        if (m->bridge) next = g_steal_pointer(&m->bridge);
        else if (m->dispatch && m->dispatch->role == MIX_BRIDGE) next = g_steal_pointer(&m->tail);
        else {
            g_clear_pointer(&m->tail, input_unref);
            next = g_steal_pointer(&m->whole);
            if (next) m->selected = next->id;
        }
        if (!next && m->ordinary) {
            next = mix_input(MIX_ORDINARY, 0, 0, m->ordinary, 0, 0, 0);
            g_clear_pointer(&m->ordinary, g_free);
        }
        mix_dispatch(m, next);
        if (next) {
            m->switching++;
            uri = g_strdup(next->uri);
        }
    } else mix_dispatch(m, NULL);
    g_mutex_unlock(&m->mu);
    return uri;
}

void aux_mix_assigned(AuxMix *m) {
    g_mutex_lock(&m->mu);
    m->switching--;
    g_cond_broadcast(&m->switched);
    g_mutex_unlock(&m->mu);
}

static gpointer dup_input(gpointer data, gpointer unused) {
    return data ? input_ref(data) : NULL;
}

static MixInput *source_input(AuxMix *m, GstObject *src) {
    MixInput *i = g_object_dup_data(G_OBJECT(src), "aux-mix-input", dup_input, NULL);
    if (i && i->epoch != m->epoch) g_clear_pointer(&i, input_unref);
    return i;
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
    MixInput *i = source_input(m, obj);
    gst_object_unref(obj);
    gboolean marked = i && i->role != MIX_BRIDGE && i->role != MIX_ORDINARY && aux_mix_live(m);
    g_clear_pointer(&i, input_unref);
    return marked ? 2 : 0;
}

typedef struct {
    gatomicrefcount refs;
    AuxMix *mix;
    MixInput *input;
    gboolean bound, entered, switched;
} MixPad;

static MixPad *mix_pad_new(AuxMix *m, MixInput *i) {
    MixPad *p = g_new0(MixPad, 1);
    g_atomic_ref_count_init(&p->refs);
    p->mix = mix_ref(m);
    p->input = i;
    return p;
}

static MixPad *mix_pad_ref(MixPad *p) {
    g_atomic_ref_count_inc(&p->refs);
    return p;
}

static void mix_pad_free(gpointer data) {
    MixPad *p = data;
    if (!g_atomic_ref_count_dec(&p->refs)) return;
    aux_mix_unref(p->mix);
    input_unref(p->input);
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
    if (GST_EVENT_TYPE(ev) == GST_EVENT_CAPS && p->input->role != MIX_ORDINARY) {
        GstCaps *caps;
        gst_event_parse_caps(ev, &caps);
        gint rate;
        if (p->input->role == MIX_BRIDGE) {
            GstAudioInfo ai;
            rate = gst_audio_info_from_caps(&ai, caps) && ai.channels == 2 &&
                GST_AUDIO_INFO_FORMAT(&ai) == GST_AUDIO_FORMAT_S16LE &&
                GST_AUDIO_INFO_LAYOUT(&ai) == GST_AUDIO_LAYOUT_INTERLEAVED ? ai.rate : 0;
        } else rate = aac_lc_rate(caps);
        g_mutex_lock(&m->mu);
        p->input->input_rate = rate;
        g_mutex_unlock(&m->mu);
    }
    if (GST_EVENT_TYPE(ev) != GST_EVENT_STREAM_START || p->bound) return GST_PAD_PROBE_OK;
    gchar *key = mix_key(ev);
    if (!key) return GST_PAD_PROBE_OK;
    p->bound = TRUE;
    g_mutex_lock(&m->mu);
    if (!m->cancelled && p->input->order > m->presented && !g_hash_table_contains(m->starts, key) &&
        g_hash_table_size(m->starts) < MIX_MAX_STARTS)
        g_hash_table_insert(m->starts, g_steal_pointer(&key), input_ref(p->input));
    g_mutex_unlock(&m->mu);
    g_free(key);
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

static gboolean input_packet(GstPadProbeInfo *info) {
    return !(GST_PAD_PROBE_INFO_TYPE(info) & GST_PAD_PROBE_TYPE_EVENT_DOWNSTREAM) ||
        GST_EVENT_TYPE(GST_PAD_PROBE_INFO_EVENT(info)) == GST_EVENT_GAP;
}

static GstPadProbeReturn input_drained(GstPad *pad, GstPadProbeInfo *info, gpointer data) {
    MixPad *p = data;
    g_mutex_lock(&p->mix->mu);
    p->mix->drained = MAX(p->mix->drained, p->input->order);
    g_cond_broadcast(&p->mix->switched);
    g_mutex_unlock(&p->mix->mu);
    return GST_PAD_PROBE_REMOVE;
}

static GstPadProbeReturn queue_output_drained(GstPad *pad, GstPadProbeInfo *info, gpointer data) {
    GstObject *parent = gst_object_get_parent(GST_OBJECT(pad));
    gboolean queued = parent && !strcmp(factory_name(parent), "multiqueue");
    gst_clear_object(&parent);
    GstPad *sink = queued ? gst_pad_get_single_internal_link(pad) : NULL;
    GstPad *upstream = sink ? gst_pad_get_peer(sink) : NULL;
    gst_clear_object(&sink);
    if (!upstream) return input_drained(pad, info, data);
    gst_pad_add_probe(upstream, GST_PAD_PROBE_TYPE_IDLE, input_drained, mix_pad_ref(data), mix_pad_free);
    gst_object_unref(upstream);
    return GST_PAD_PROBE_REMOVE;
}

static GstPadProbeReturn input_switched(GstPad *pad, GstPadProbeInfo *info, gpointer data) {
    if (!input_packet(info)) return GST_PAD_PROBE_OK;
    MixPad *p = data;
    AuxMix *m = p->mix;
    g_mutex_lock(&m->mu);
    if (!p->switched) {
        p->switched = TRUE;
        m->switching--;
        g_cond_broadcast(&m->switched);
    }
    g_mutex_unlock(&m->mu);
    return GST_PAD_PROBE_REMOVE;
}

#define MIX_PACKETS (GST_PAD_PROBE_TYPE_EVENT_DOWNSTREAM | GST_PAD_PROBE_TYPE_BUFFER | GST_PAD_PROBE_TYPE_BUFFER_LIST)

static GstPadProbeReturn guard_switch(GstPad *internal, GstPadProbeInfo *info, gpointer data) {
    MixPad *p = data;
    AuxMix *m = p->mix;
    GstPad *src;
    if (!input_packet(info)) {
        if (GST_EVENT_TYPE(GST_PAD_PROBE_INFO_EVENT(info)) == GST_EVENT_EOS && (src = gst_pad_get_peer(internal))) {
            gst_pad_add_probe(src, GST_PAD_PROBE_TYPE_IDLE, aux_mix_exact(m) ? queue_output_drained : input_drained,
                mix_pad_ref(p), mix_pad_free);
            gst_object_unref(src);
        }
        return GST_PAD_PROBE_OK;
    }
    if (p->entered || p->input->order == 1) return GST_PAD_PROBE_OK;
    g_mutex_lock(&m->mu);
    while (!m->cancelled && m->drained + 1 < p->input->order) g_cond_wait(&m->switched, &m->mu);
    if (m->cancelled) {
        g_mutex_unlock(&m->mu);
        return GST_PAD_PROBE_DROP;
    }
    p->entered = TRUE;
    m->switching++;
    g_mutex_unlock(&m->mu);
    GstProxyPad *outer = gst_proxy_pad_get_internal(GST_PROXY_PAD(internal));
    src = gst_pad_get_peer(internal);
    if (!outer || !src) {
        gst_clear_object(&outer);
        gst_clear_object(&src);
        input_switched(internal, info, p);
        return GST_PAD_PROBE_DROP;
    }
    gst_pad_add_probe(GST_PAD(outer), MIX_PACKETS, input_switched, mix_pad_ref(p), mix_pad_free);
    gst_pad_add_probe(src, GST_PAD_PROBE_TYPE_IDLE, input_switched, mix_pad_ref(p), mix_pad_free);
    gst_object_unref(outer);
    gst_object_unref(src);
    return GST_PAD_PROBE_OK;
}

static void observe_pad(GstElement *src, GstPad *pad, gpointer data) {
    AuxMix *m = data;
    if (!GST_IS_GHOST_PAD(pad)) return;
    MixInput *i = source_input(m, GST_OBJECT(src));
    if (!i) return;
    MixPad *p = mix_pad_new(m, i);
    GstProxyPad *internal = gst_proxy_pad_get_internal(GST_PROXY_PAD(pad));
    g_mutex_lock(&m->watch_mu);
    if (aux_mix_exact(m)) {
        MixWatch *w = new_watch_locked(m, G_OBJECT(pad));
        if (w) w->id = gst_pad_add_probe(pad, GST_PAD_PROBE_TYPE_EVENT_DOWNSTREAM, bind_input, mix_pad_ref(p), mix_pad_free);
    }
    MixWatch *w = new_watch_locked(m, G_OBJECT(internal));
    if (w) w->id = gst_pad_add_probe(GST_PAD(internal), MIX_PACKETS, guard_switch, mix_pad_ref(p), mix_pad_free);
    g_mutex_unlock(&m->watch_mu);
    gst_object_unref(internal);
    g_mutex_lock(&m->mu);
    i->exposed = TRUE;
    g_cond_broadcast(&m->switched);
    g_mutex_unlock(&m->mu);
    mix_pad_free(p);
}

static void watch_input(GstElement *e, const gchar *signal, GCallback fn, AuxMix *m) {
    g_mutex_lock(&m->watch_mu);
    MixWatch *w = new_watch_locked(m, G_OBJECT(e));
    if (w) w->id = g_signal_connect_data(e, signal, fn, mix_ref(m), mix_closure_unref, 0);
    g_mutex_unlock(&m->watch_mu);
}

static GstPadProbeReturn first_payload(GstPad *pad, GstPadProbeInfo *info, gpointer data) {
    if ((GST_PAD_PROBE_INFO_TYPE(info) & GST_PAD_PROBE_TYPE_EVENT_DOWNSTREAM) &&
        GST_EVENT_TYPE(GST_PAD_PROBE_INFO_EVENT(info)) != GST_EVENT_CAPS) return GST_PAD_PROBE_OK;
    MixPad *p = data;
    g_mutex_lock(&p->mix->mu);
    gboolean accept = !p->mix->resetting;
    if (accept) p->input->receiving = TRUE;
    g_mutex_unlock(&p->mix->mu);
    return accept ? GST_PAD_PROBE_REMOVE : GST_PAD_PROBE_DROP;
}

static gint compare_factory(gconstpointer item, gconstpointer name) {
    return strcmp(factory_name(g_value_get_object(item)), name);
}

static void sync_initial_decoder(GstObject *source_bin) {
    GstObject *parent = gst_object_get_parent(source_bin);
    if (!parent) return;
    if (GST_IS_BIN(parent)) {
        GstIterator *children = gst_bin_iterate_elements(GST_BIN(parent));
        GValue child = G_VALUE_INIT;
        if (gst_iterator_find_custom(children, compare_factory, &child, "decodebin3")) {
            GstElement *decoder = g_value_get_object(&child);
            GstState state;
            gst_element_get_state(decoder, &state, NULL, 0);
            if (state < GST_STATE_PAUSED) gst_element_sync_state_with_parent(decoder);
            g_value_unset(&child);
        }
        gst_iterator_free(children);
    }
    gst_object_unref(parent);
}

static void mix_source_setup(GstElement *playbin, GstElement *src, gpointer data) {
    AuxMix *m = data;
    GstObject *bin = input_bin(src);
    if (!bin) return;
    gchar *uri = NULL;
    g_object_get(bin, "uri", &uri, NULL);
    g_mutex_lock(&m->mu);
    MixInput *i = m->dispatch && !g_strcmp0(m->dispatch->uri, uri) ? input_ref(m->dispatch) : NULL;
    g_mutex_unlock(&m->mu);
    g_free(uri);
    if (i) {
        if (i->role == MIX_A && i->order == 1) sync_initial_decoder(bin);
        g_object_set_data_full(G_OBJECT(bin), "aux-mix-input", i, input_unref);
        watch_input(GST_ELEMENT(bin), "pad-added", G_CALLBACK(observe_pad), m);
        GstPad *out = gst_element_get_static_pad(src, "src");
        if (out) {
            g_object_set_data_full(G_OBJECT(src), "aux-mix-input", input_ref(i), input_unref);
            gst_pad_add_probe(out, MIX_PACKETS, first_payload, mix_pad_new(m, input_ref(i)), mix_pad_free);
            g_weak_ref_set(&m->source, src);
            gst_object_unref(out);
        }
    }
    gst_object_unref(bin);
}

static void mix_element_setup(GstElement *playbin, GstElement *e, gpointer data) {
    if (!strcmp(factory_name(GST_OBJECT(e)), "parsebin"))
        watch_input(e, "autoplug-select", G_CALLBACK(select_parser), data);
}

extern gboolean aux_uri_is_whole_track(const gchar *uri);

static gboolean drained_start(gpointer key, gpointer value, gpointer current) {
    return ((MixInput *)value)->order <= ((MixInput *)current)->order;
}

static gboolean mix_stream_start(AuxMix *m, GstEvent *ev) {
    gchar *key = mix_key(ev);
    if (key && !g_strcmp0(m->key, key)) { g_free(key); return TRUE; }
    gpointer old_key = NULL, input = NULL;
    g_mutex_lock(&m->mu);
    if (key && g_hash_table_steal_extended(m->starts, key, &old_key, &input))
        g_hash_table_foreach_remove(m->starts, drained_start, input);
    g_mutex_unlock(&m->mu);
    g_free(old_key);
    if (!input) { g_free(key); return FALSE; }
    MixInput *next = input;
    if (m->current && next->order <= m->current->order) {
        input_unref(next);
        g_free(key);
        return FALSE;
    }
    if (next->role == MIX_BRIDGE && m->current && m->current->id == next->parent)
        next->source = m->current->source + m->frames - m->origin;
    g_free(m->key);
    m->key = key;
    g_clear_pointer(&m->current, input_unref);
    m->current = next;
    m->exact_segment = FALSE;
    m->left = next->trim;
    m->notify = TRUE;
    return TRUE;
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
        if (m->current && (m->current->role == MIX_BRIDGE || m->current->role == MIX_B))
            mix_format_error(m, pad);
        return;
    }
    gint rate = m->audio.rate;
    GstAudioFormat fmt = GST_AUDIO_INFO_FORMAT(&m->audio);
    gboolean stereo = m->audio.channels == 2 && (rate == 44100 || rate == 48000) &&
        GST_AUDIO_INFO_LAYOUT(&m->audio) == GST_AUDIO_LAYOUT_INTERLEAVED &&
        (fmt == GST_AUDIO_FORMAT_S16LE || fmt == GST_AUDIO_FORMAT_F32LE);
    g_mutex_lock(&m->mu);
    guint role = m->current->role;
    m->exact_segment = role != MIX_ORDINARY && stereo && rate == m->current->input_rate &&
        (!m->current->rate || rate == m->current->rate) && seg.rate == 1.0 && seg.applied_rate == 1.0 && seg.start == 0;
    m->current->ready_rate = m->exact_segment ? rate : 0;
    g_mutex_unlock(&m->mu);
    if (m->exact_segment) {
        if (m->timeline_rate != rate) {
            m->timeline_rate = rate;
            m->rate_base = m->end_ns;
            m->frames = 0;
        }
        m->origin = m->frames;
        seg.start = seg.time = seg.position = 0;
        seg.stop = GST_CLOCK_TIME_NONE;
        seg.base = m->rate_base + gst_util_uint64_scale(m->origin, GST_SECOND, rate);
    } else {
        if (role == MIX_BRIDGE || role == MIX_B) { mix_format_error(m, pad); return; }
        m->timeline_rate = 0;
        seg.base = m->end_ns;
        guint64 delay_frames = m->current->trim;
        if (!delay_frames && (role != MIX_ORDINARY || aux_uri_is_whole_track(m->current->uri)))
            delay_frames = 2112;
        if (delay_frames)
            seg.start += gst_util_uint64_scale(delay_frames, GST_SECOND, rate);
        seg.position = MAX(seg.position, seg.start);
    }
    m->base = seg.base;
    m->start = seg.start;
    GstEvent *next = gst_event_new_segment(&seg);
    gst_event_set_seqnum(next, gst_event_get_seqnum(ev));
    gst_event_unref(ev);
    GST_PAD_PROBE_INFO_DATA(info) = next;
}

typedef struct {
    AuxMix *mix;
    GstPad *sink;
    GstEvent *event;
} MixMarker;

static void mix_marker_free(gpointer data) {
    MixMarker *marker = data;
    g_clear_pointer(&marker->event, gst_event_unref);
    gst_object_unref(marker->sink);
    aux_mix_unref(marker->mix);
    g_free(marker);
}

static GstPadProbeReturn mix_send_after_push(GstPad *src, GstPadProbeInfo *info, gpointer data) {
    MixMarker *marker = data;
    if ((GST_PAD_PROBE_INFO_TYPE(info) & GST_PAD_PROBE_TYPE_PUSH) &&
        gst_pad_get_last_flow_return(src) == GST_FLOW_OK && aux_mix_live(marker->mix))
        gst_pad_send_event(marker->sink, g_steal_pointer(&marker->event));
    return GST_PAD_PROBE_REMOVE;
}

static void mix_mark_push(AuxMix *m, GstPad *sink, GstEvent *event) {
    GstPad *src = gst_pad_get_peer(sink);
    if (!src) { gst_event_unref(event); return; }
    MixMarker *marker = g_new(MixMarker, 1);
    marker->mix = mix_ref(m);
    marker->sink = gst_object_ref(sink);
    marker->event = event;
    gst_pad_add_probe(src, GST_PAD_PROBE_TYPE_PUSH | GST_PAD_PROBE_TYPE_IDLE, mix_send_after_push, marker, mix_marker_free);
    gst_object_unref(src);
}

static GstPadProbeReturn mix_buffer(AuxMix *m, GstPad *pad, GstPadProbeInfo *info) {
    GstBuffer *buf = GST_PAD_PROBE_INFO_BUFFER(info);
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
        guint64 before = m->rate_base + gst_util_uint64_scale(m->frames, GST_SECOND, rate);
        GST_BUFFER_PTS(buf) = before - m->base;
        GST_BUFFER_DTS(buf) = GST_CLOCK_TIME_NONE;
        GST_BUFFER_OFFSET(buf) = m->frames - m->origin;
        m->frames += n - drop;
        GST_BUFFER_OFFSET_END(buf) = m->frames - m->origin;
        m->end_ns = m->rate_base + gst_util_uint64_scale(m->frames, GST_SECOND, rate);
        GST_BUFFER_DURATION(buf) = m->end_ns - before;
    } else {
        if (!GST_BUFFER_PTS_IS_VALID(buf) || !GST_BUFFER_DURATION_IS_VALID(buf)) return GST_PAD_PROBE_OK;
        guint64 end = GST_BUFFER_PTS(buf) + GST_BUFFER_DURATION(buf);
        if (end <= m->start) return GST_PAD_PROBE_OK;
        m->end_ns = m->base + end - m->start;
    }
    if (m->notify) {
        m->notify = FALSE;
        MixInput *i = m->current;
        const gchar *name = i->role == MIX_A ? "aux-mix-origin" : "aux-mix-boundary";
        GstStructure *s = gst_structure_new(name, "epoch", G_TYPE_UINT64, m->epoch,
            "serial", G_TYPE_UINT64, i->order, "generation", G_TYPE_UINT64, i->parent,
            "child", G_TYPE_UINT64, i->id, "role", G_TYPE_UINT, i->role,
            "source", G_TYPE_UINT64, i->source, "running", G_TYPE_UINT64, m->base, NULL);
        if (i->role == MIX_WHOLE || i->role == MIX_ORDINARY) gst_structure_set(s, "uri", G_TYPE_STRING, i->uri, NULL);
        GstMessage *msg = gst_message_new_application(NULL, s);
        GstEvent *marker = gst_event_new_sink_message("aux-mix-boundary", msg);
        gst_message_unref(msg);
        GST_EVENT_TIMESTAMP(marker) = MAX(m->start, GST_BUFFER_PTS(buf));
        mix_mark_push(m, pad, marker);
    }
    return GST_PAD_PROBE_OK;
}

static GstPadProbeReturn mix_pcm(GstPad *pad, GstPadProbeInfo *info, gpointer data) {
    AuxMix *m = data;
    gboolean buffer = GST_PAD_PROBE_INFO_TYPE(info) & GST_PAD_PROBE_TYPE_BUFFER;
    GstEvent *ev = buffer ? NULL : GST_PAD_PROBE_INFO_EVENT(info);
    if (buffer && m->invalid) return GST_PAD_PROBE_DROP;
    if (ev && GST_EVENT_TYPE(ev) == GST_EVENT_FLUSH_START) aux_mix_cancel(m, 0);
    if ((ev && !GST_EVENT_IS_SERIALIZED(ev)) || !aux_mix_live(m)) return GST_PAD_PROBE_OK;
    if (buffer) return mix_buffer(m, pad, info);
    switch (GST_EVENT_TYPE(ev)) {
    case GST_EVENT_STREAM_START: if (!mix_stream_start(m, ev)) return GST_PAD_PROBE_DROP; break;
    case GST_EVENT_SEGMENT: mix_segment(m, pad, info); break;
    default: break;
    }
    return GST_PAD_PROBE_OK;
}

static void mix_message(GstBus *bus, GstMessage *msg, gpointer data) {
    AuxMix *m = data;
    if (GST_MESSAGE_TYPE(msg) == GST_MESSAGE_ERROR || GST_MESSAGE_TYPE(msg) == GST_MESSAGE_EOS) {
        g_mutex_lock(&m->mu);
        if (m->terminal != GST_MESSAGE_ERROR) m->terminal = GST_MESSAGE_TYPE(msg);
        g_cond_broadcast(&m->switched);
        g_mutex_unlock(&m->mu);
        return;
    }
    if (GST_MESSAGE_TYPE(msg) != GST_MESSAGE_APPLICATION) return;
    const GstStructure *s = gst_message_get_structure(msg);
    guint64 epoch, parent, child, serial, base;
    guint role;
    if (!s || !(gst_structure_has_name(s, "aux-mix-boundary") || gst_structure_has_name(s, "aux-mix-origin")) ||
        !gst_structure_get_uint64(s, "epoch", &epoch) || epoch != m->epoch ||
        !gst_structure_get_uint64(s, "generation", &parent) || !gst_structure_get_uint64(s, "child", &child) ||
        !gst_structure_get_uint64(s, "serial", &serial) || !gst_structure_get_uint64(s, "running", &base) ||
        !gst_structure_get_uint(s, "role", &role)) return;
    g_mutex_lock(&m->mu);
    if (!m->cancelled && serial > m->presented && (role == MIX_ORDINARY || parent == m->owner) &&
        ((role != MIX_WHOLE && role != MIX_B) || child == m->selected)) {
        m->presented = serial;
        m->audible = child;
        m->audible_base = base;
        if (role != MIX_BRIDGE) {
            m->owner = role == MIX_B && !child ? parent : child;
            if (role != MIX_A) m->selected = 0;
        }
    }
    g_mutex_unlock(&m->mu);
}

gint64 aux_mix_elapsed(AuxMix *m, GstElement *p, guint64 id) {
    g_mutex_lock(&m->mu);
    gboolean audible = !m->cancelled && id && id == m->audible;
    gboolean pending = !m->cancelled && id && ((!m->presented && id == m->epoch) ||
        m->selected == id || (m->whole && m->whole->id == id) || (m->tail && m->tail->id == id));
    guint64 origin = m->audible_base;
    g_mutex_unlock(&m->mu);
    if (!audible) return pending ? 0 : -1;
    GST_OBJECT_LOCK(p);
    GstClock *clock = GST_STATE(p) == GST_STATE_PLAYING && GST_STATE_TARGET(p) == GST_STATE_PLAYING && p->clock ?
        gst_object_ref(p->clock) : NULL;
    GstClockTime base = p->base_time, now = p->start_time;
    GST_OBJECT_UNLOCK(p);
    if (clock) {
        GstClockTime t = gst_clock_get_time(clock);
        now = t >= base ? t - base : 0;
        gst_object_unref(clock);
    }
    return GST_CLOCK_TIME_IS_VALID(now) && now >= origin ? (gint64)(now - origin) : 0;
}

gulong aux_mix_install(AuxMix *m, GstElement *p, GstPad *pad) {
    GstBus *bus = gst_element_get_bus(p);
    m->messages = g_signal_connect_data(bus, "sync-message", G_CALLBACK(mix_message),
        mix_ref(m), mix_closure_unref, 0);
    gst_bus_enable_sync_message_emission(bus);
    gst_object_unref(bus);
    m->source_setup = g_signal_connect_data(p, "source-setup", G_CALLBACK(mix_source_setup),
        mix_ref(m), mix_closure_unref, 0);
    if (!aux_mix_exact(m)) return 0;
    m->setup = g_signal_connect_data(p, "element-setup", G_CALLBACK(mix_element_setup),
        mix_ref(m), mix_closure_unref, 0);
    return gst_pad_add_probe(pad, GST_PAD_PROBE_TYPE_EVENT_DOWNSTREAM | GST_PAD_PROBE_TYPE_EVENT_FLUSH |
        GST_PAD_PROBE_TYPE_BUFFER, mix_pcm, mix_ref(m), aux_mix_unref);
}

void aux_mix_disconnect(AuxMix *m, GstElement *p) {
    GstBus *bus = gst_element_get_bus(p);
    g_signal_handler_disconnect(bus, m->messages);
    gst_bus_disable_sync_message_emission(bus);
    gst_object_unref(bus);
    if (m->setup) g_signal_handler_disconnect(p, m->setup);
    g_signal_handler_disconnect(p, m->source_setup);
    g_mutex_lock(&m->watch_mu);
    GPtrArray *watches = g_steal_pointer(&m->watches);
    g_mutex_unlock(&m->watch_mu);
    g_ptr_array_unref(watches);
}
*/
import "C"

import (
	"net/url"
	"strings"
	"time"
	"unsafe"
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

type AutoMixInput struct {
	Generation uint64
	AutoMixTail
}

type AutoMixBoundary struct {
	Generation  uint64
	Role        AutoMixRole
	SourceFrame int64
	RunningTime time.Duration
}

type mixSession struct {
	native               *C.AuxMix
	epoch, owner, serial uint64
	phase                AutoMixRole
}

func (s *mixSession) advance(serial, parent, child uint64, role AutoMixRole) bool {
	if serial <= s.serial || (role != C.MIX_ORDINARY && parent != s.owner) {
		return false
	}
	switch role {
	case AutoMixBridge:
		if s.phase != 0 {
			return false
		}
		s.phase = role
	case AutoMixB:
		if s.phase != AutoMixBridge {
			return false
		}
		s.owner, s.phase = child, 0
	case C.MIX_WHOLE, C.MIX_ORDINARY:
		if s.phase != 0 {
			return false
		}
		s.owner = child
	default:
		return false
	}
	s.serial = serial
	return true
}

func (p *Player) AutoMixSupported() bool { return p.mixCapable }

func (p *Player) OnAutoMixBoundary(fn func(AutoMixBoundary)) {
	p.mu.Lock()
	p.onBoundary = fn
	p.mu.Unlock()
}

func (p *Player) AutoMixReadAhead(generation uint64) (time.Duration, bool) {
	p.staging.RLock()
	defer p.staging.RUnlock()
	if s := p.mix.Load(); s != nil {
		ns := C.aux_mix_elapsed(s.native, p.pipeline, C.guint64(generation))
		if ns >= 0 {
			return time.Duration(ns), true
		}
	}
	return 0, false
}

func wholeMixURI(uri string) bool {
	if strings.ContainsRune(uri, 0) || !uriIsWholeTrack(uri) {
		return false
	}
	u, err := url.Parse(uri)
	if err != nil {
		return false
	}
	q, err := url.ParseQuery(u.RawQuery)
	return err == nil && !q.Has("automix_r") && !q.Has("start_seg")
}

func (t AutoMixTail) valid() bool {
	return (t.Rate == 44100 || t.Rate == 48000) && t.TrimFrames >= 0 && t.SourceFrame >= 0 &&
		t.URI != "" && !strings.ContainsRune(t.URI, 0)
}

func (p *Player) SetNextAutoMixInput(parent uint64, whole AutoMixInput) bool {
	return whole.TrimFrames == 2112 && whole.SourceFrame == 0 && wholeMixURI(whole.URI) &&
		p.registerAutoMix(parent, whole, 1)
}

func (p *Player) RegisterAutoMixTail(parent uint64, tail AutoMixInput) bool {
	return p.registerAutoMix(parent, tail, 0)
}

func (p *Player) registerAutoMix(parent uint64, input AutoMixInput, whole C.gboolean) bool {
	if !input.valid() {
		return false
	}
	cs := C.CString(input.URI)
	defer C.free(unsafe.Pointer(cs))
	p.staging.Lock()
	defer p.staging.Unlock()
	s := p.mix.Load()
	if s == nil || input.Generation <= p.lastGeneration || C.aux_mix_register(s.native, whole,
		C.guint64(parent), C.guint64(input.Generation), cs, C.gint(input.Rate), C.guint64(input.TrimFrames), C.guint64(input.SourceFrame)) == 0 {
		return false
	}
	p.lastGeneration = input.Generation
	return true
}

func (p *Player) WithdrawAutoMixInput(parent, child uint64, fallbackURI string) bool {
	if strings.ContainsRune(fallbackURI, 0) {
		return false
	}
	var uri *C.char
	if fallbackURI != "" {
		uri = C.CString(fallbackURI)
		defer C.free(unsafe.Pointer(uri))
	}
	p.staging.RLock()
	defer p.staging.RUnlock()
	s := p.mix.Load()
	return s != nil && child != 0 && C.aux_mix_withdraw(s.native, C.guint64(parent), C.guint64(child), uri) != 0
}

func (p *Player) StageAutoMixInput(parent uint64, bridgeURI string, tail AutoMixInput) bool {
	return tail.Generation != 0 && p.stageAutoMix(parent, bridgeURI, tail)
}

func (p *Player) StageAutoMix(generation uint64, bridgeURI string, tail AutoMixTail) bool {
	return p.stageAutoMix(generation, bridgeURI, AutoMixInput{AutoMixTail: tail})
}

func (p *Player) stageAutoMix(parent uint64, bridgeURI string, tail AutoMixInput) bool {
	if !tail.valid() || bridgeURI == "" || strings.ContainsRune(bridgeURI, 0) {
		return false
	}
	bridge, b := C.CString(bridgeURI), C.CString(tail.URI)
	defer C.free(unsafe.Pointer(bridge))
	defer C.free(unsafe.Pointer(b))
	p.staging.RLock()
	defer p.staging.RUnlock()
	s := p.mix.Load()
	return s != nil && C.aux_mix_stage(s.native, C.guint64(parent), bridge, C.guint64(tail.Generation), b,
		C.gint(tail.Rate), C.guint64(tail.TrimFrames), C.guint64(tail.SourceFrame)) != 0
}
