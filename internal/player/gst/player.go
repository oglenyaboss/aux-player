//go:build linux

// Package gst provides a GStreamer-backed audio player for URI-based streams.
// It wraps a playbin3 (or playbin fallback) pipeline via CGO, handling HLS
// manifests, plain HTTPS audio files, and eventual authenticated streams.
package gst

/*
#cgo pkg-config: gstreamer-1.0
#cgo LDFLAGS: -lm
#include <gst/gst.h>
#include <arpa/inet.h>
#include <math.h>
#include <netinet/in.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <unistd.h>

#define AUX_EQ_BANDS 10

static const double aux_eq_freqs[AUX_EQ_BANDS] = {
    29.0, 59.0, 119.0, 237.0, 474.0, 947.0, 1889.0, 3770.0, 7523.0, 15011.0
};

typedef struct {
    double b0, b1, b2, a1, a2;
    double z1[2], z2[2];
    gboolean active;
} AuxBiquad;

static void aux_biquad_design(AuxBiquad* bq, double fs, double f0, double gain_db) {
    if (fabs(gain_db) < 0.01 || fs <= 0.0 || f0 >= fs * 0.45) {
        bq->active = FALSE;
        return;
    }
    double A = pow(10.0, gain_db / 40.0);
    double w0 = 2.0 * 3.14159265358979323846 * f0 / fs;
    double alpha = sin(w0) / (2.0 * 1.4);
    double cw = cos(w0);
    double a0 = 1.0 + alpha / A;
    bq->b0 = (1.0 + alpha * A) / a0;
    bq->b1 = (-2.0 * cw) / a0;
    bq->b2 = (1.0 - alpha * A) / a0;
    bq->a1 = (-2.0 * cw) / a0;
    bq->a2 = (1.0 - alpha / A) / a0;
    bq->active = TRUE;
}

static inline double aux_biquad_run(AuxBiquad* bq, double x, int ch) {
    double y = bq->b0 * x + bq->z1[ch];
    bq->z1[ch] = bq->b1 * x - bq->a1 * y + bq->z2[ch];
    bq->z2[ch] = bq->b2 * x - bq->a2 * y;
    return y;
}

typedef struct AuxMix AuxMix;
extern AuxMix *aux_mix_new(guint64, const gchar *);
extern void aux_mix_unref(gpointer);
extern gboolean aux_mix_cancel(AuxMix *, guint64);
extern gboolean aux_mix_live(AuxMix *);
extern gboolean aux_mix_exact(AuxMix *);
extern void aux_mix_set_next(AuxMix *, const gchar *);
extern gboolean aux_mix_withdraw_next_uri(AuxMix *, const gchar *);
extern gchar *aux_mix_next(AuxMix *, gboolean *);
extern void aux_mix_assigned(AuxMix *);
extern void aux_mix_quiesce(AuxMix *);
extern void aux_mix_reset(AuxMix *, GstElement *, GstState);
extern gulong aux_mix_install(AuxMix *, GstElement *, GstPad *);
extern void aux_mix_disconnect(AuxMix *, GstElement *);

typedef struct {
    GMutex mu;
    AuxMix *mix;
    gboolean stopped_exact;
    GstPad *filter_pad;
    gulong mode_probe;
    gchar* next_uri;
    gchar* taken_uri;
    gboolean trim_next; // the next stream to start is a whole track
    gboolean trim_cur;  // the current stream's first segment still needs trimming
    guint64 seek_trim_next;
    guint64 seek_trim_cur;
    guint64 trimmed;    // time cut from earlier streams since the last flush
    gdouble eq_gains[AUX_EQ_BANDS];
    guint32 eq_ver;
    guint32 eq_seen;
    gint eq_rate;
    AuxBiquad eq_bank[AUX_EQ_BANDS];
} AuxGstState;

// ── Embedded GstElement: aux_aac_parse ────────────────────────────────────
// Parses ADTS AAC frames into raw AAC frames with codec_data (AudioSpecificConfig)
// and TIME segments so decodebin3/playbin3 works without gst-plugins-good's aacparse.

typedef struct {
    GstElement parent;
    GstPad* sinkpad;
    GstPad* srcpad;
    GByteArray* adapter;
    GstEvent* pending_segment;
    gint rate;
    gint channels;
    gboolean caps_set;
    gboolean synced;
    guint8 hdr_proto[4];
    guint64 frames_pushed;
} AuxAacParse;

typedef struct {
    GstElementClass parent_class;
} AuxAacParseClass;

static GType aux_aac_parse_get_type(void);
G_DEFINE_TYPE(AuxAacParse, aux_aac_parse, GST_TYPE_ELEMENT)

static GstStaticPadTemplate aux_aac_sink_tmpl = GST_STATIC_PAD_TEMPLATE(
    "sink",
    GST_PAD_SINK,
    GST_PAD_ALWAYS,
    GST_STATIC_CAPS("audio/mpeg, mpegversion=(int){ 2, 4 }")
);

static GstStaticPadTemplate aux_aac_src_tmpl = GST_STATIC_PAD_TEMPLATE(
    "src",
    GST_PAD_SRC,
    GST_PAD_ALWAYS,
    GST_STATIC_CAPS("audio/mpeg, framed=(boolean)true, mpegversion=(int){ 2, 4 }, stream-format=(string){ raw, adts }")
);

static const int aux_adts_rates[16] = {
    96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050,
    16000, 12000, 11025, 8000, 7350, 0, 0, 0
};

static GstFlowReturn aux_aac_parse_chain(GstPad* pad, GstObject* parent, GstBuffer* buf) {
    AuxAacParse* self = (AuxAacParse*)parent;
    GstMapInfo map;
    if (gst_buffer_map(buf, &map, GST_MAP_READ)) {
        g_byte_array_append(self->adapter, map.data, map.size);
        gst_buffer_unmap(buf, &map);
    }
    gst_buffer_unref(buf);

    GstFlowReturn ret = GST_FLOW_OK;
    guint offset = 0;
    guint len = self->adapter->len;
    const guint8* data = self->adapter->data;

    while (offset + 7 <= len) {
        if (data[offset] != 0xFF || (data[offset + 1] & 0xF6) != 0xF0) {
            self->synced = FALSE;
            offset++;
            continue;
        }
        guint hdr_len = (data[offset + 1] & 0x01) ? 7 : 9;
        guint frame_len = ((guint)(data[offset + 3] & 0x03) << 11) |
                          ((guint)data[offset + 4] << 3) |
                          ((guint)(data[offset + 5] >> 5) & 0x07);
        int freq_idx = (data[offset + 2] >> 2) & 0x0F;
        int chan_cfg = ((data[offset + 2] & 0x01) << 2) | ((data[offset + 3] >> 6) & 0x03);
        int rate = aux_adts_rates[freq_idx];
        if (frame_len <= hdr_len || rate <= 0 || chan_cfg == 0) {
            self->synced = FALSE;
            offset++;
            continue;
        }
        if (self->synced &&
            (data[offset + 1] != self->hdr_proto[1] ||
             data[offset + 2] != self->hdr_proto[2] ||
             (data[offset + 3] & 0xFC) != (self->hdr_proto[3] & 0xFC))) {
            self->synced = FALSE;
            offset++;
            continue;
        }
        if (offset + frame_len > len) {
            break;
        }
        // When unsynced, verify that the byte immediately after this candidate
        // frame is another valid ADTS header with matching stream parameters.
        if (!self->synced) {
            if (offset + frame_len + 7 <= len) {
                const guint8* next = data + offset + frame_len;
                if (next[0] != 0xFF ||
                    next[1] != data[offset + 1] ||
                    next[2] != data[offset + 2] ||
                    (next[3] & 0xFC) != (data[offset + 3] & 0xFC)) {
                    offset++;
                    continue;
                }
            } else if (offset > 0) {
                // Wait for more bytes to confirm mid-buffer resync candidate.
                break;
            }
            self->synced = TRUE;
            memcpy(self->hdr_proto, data + offset, 4);
        }

        int profile = ((data[offset + 2] >> 6) & 0x03) + 1;
        int channels = (chan_cfg == 7) ? 8 : chan_cfg;
        if (!self->caps_set || self->rate != rate || self->channels != channels) {
            self->rate = rate;
            self->channels = channels;
            self->caps_set = TRUE;

            guint8 asc[2];
            asc[0] = (guint8)((profile << 3) | ((freq_idx >> 1) & 0x07));
            asc[1] = (guint8)(((freq_idx & 0x01) << 7) | (chan_cfg << 3));
            GstBuffer* codec_buf = gst_buffer_new_allocate(NULL, 2, NULL);
            gst_buffer_fill(codec_buf, 0, asc, 2);

            GstCaps* caps = gst_caps_new_simple("audio/mpeg",
                "mpegversion", G_TYPE_INT, 4,
                "framed", G_TYPE_BOOLEAN, TRUE,
                "stream-format", G_TYPE_STRING, "raw",
                "rate", G_TYPE_INT, rate,
                "channels", G_TYPE_INT, channels,
                "codec_data", GST_TYPE_BUFFER, codec_buf,
                NULL);
            gst_buffer_unref(codec_buf);
            gst_pad_set_caps(self->srcpad, caps);
            gst_caps_unref(caps);

            if (self->pending_segment) {
                gst_pad_push_event(self->srcpad, self->pending_segment);
                self->pending_segment = NULL;
            } else {
                GstSegment seg;
                gst_segment_init(&seg, GST_FORMAT_TIME);
                gst_pad_push_event(self->srcpad, gst_event_new_segment(&seg));
            }
        }

        guint raw_len = frame_len - hdr_len;
        GstBuffer* out = gst_buffer_new_allocate(NULL, raw_len, NULL);
        gst_buffer_fill(out, 0, data + offset + hdr_len, raw_len);
        GstClockTime pts = gst_util_uint64_scale_int(self->frames_pushed * 1024, GST_SECOND, rate);
        GstClockTime dur = gst_util_uint64_scale_int(1024, GST_SECOND, rate);
        GST_BUFFER_PTS(out) = pts;
        GST_BUFFER_DTS(out) = pts;
        GST_BUFFER_DURATION(out) = dur;
        self->frames_pushed++;

        offset += frame_len;
        ret = gst_pad_push(self->srcpad, out);
        if (ret != GST_FLOW_OK) {
            break;
        }
    }

    if (offset > 0) {
        g_byte_array_remove_range(self->adapter, 0, offset);
    }
    return ret;
}

static gboolean aux_aac_parse_sink_event(GstPad* pad, GstObject* parent, GstEvent* event) {
    AuxAacParse* self = (AuxAacParse*)parent;
    switch (GST_EVENT_TYPE(event)) {
    case GST_EVENT_STREAM_START:
        g_byte_array_set_size(self->adapter, 0);
        if (self->pending_segment) {
            gst_event_unref(self->pending_segment);
            self->pending_segment = NULL;
        }
        self->synced = FALSE;
        self->frames_pushed = 0;
        return gst_pad_event_default(pad, parent, event);
    case GST_EVENT_CAPS:
        gst_event_unref(event);
        return TRUE;
    case GST_EVENT_SEGMENT: {
        self->frames_pushed = 0;
        GstSegment seg;
        gst_segment_init(&seg, GST_FORMAT_TIME);
        GstEvent* tev = gst_event_new_segment(&seg);
        gst_event_set_seqnum(tev, gst_event_get_seqnum(event));
        gst_event_unref(event);
        if (self->caps_set) {
            return gst_pad_push_event(self->srcpad, tev);
        }
        if (self->pending_segment) gst_event_unref(self->pending_segment);
        self->pending_segment = tev;
        return TRUE;
    }
    case GST_EVENT_FLUSH_STOP:
        g_byte_array_set_size(self->adapter, 0);
        if (self->pending_segment) {
            gst_event_unref(self->pending_segment);
            self->pending_segment = NULL;
        }
        self->synced = FALSE;
        self->frames_pushed = 0;
        return gst_pad_event_default(pad, parent, event);
    case GST_EVENT_EOS:
        g_byte_array_set_size(self->adapter, 0);
        self->synced = FALSE;
        return gst_pad_event_default(pad, parent, event);
    default:
        return gst_pad_event_default(pad, parent, event);
    }
}

static GstStateChangeReturn aux_aac_parse_change_state(GstElement* element, GstStateChange transition) {
    AuxAacParse* self = (AuxAacParse*)element;
    GstStateChangeReturn ret = GST_ELEMENT_CLASS(aux_aac_parse_parent_class)->change_state(element, transition);
    if (transition == GST_STATE_CHANGE_PAUSED_TO_READY) {
        g_byte_array_set_size(self->adapter, 0);
        if (self->pending_segment) {
            gst_event_unref(self->pending_segment);
            self->pending_segment = NULL;
        }
        self->caps_set = FALSE;
        self->synced = FALSE;
        self->frames_pushed = 0;
    }
    return ret;
}

static void aux_aac_parse_finalize(GObject* object) {
    AuxAacParse* self = (AuxAacParse*)object;
    if (self->pending_segment) {
        gst_event_unref(self->pending_segment);
        self->pending_segment = NULL;
    }
    if (self->adapter) {
        g_byte_array_free(self->adapter, TRUE);
        self->adapter = NULL;
    }
    G_OBJECT_CLASS(aux_aac_parse_parent_class)->finalize(object);
}

static void aux_aac_parse_class_init(AuxAacParseClass* klass) {
    GObjectClass* gobject_class = G_OBJECT_CLASS(klass);
    GstElementClass* element_class = GST_ELEMENT_CLASS(klass);
    gobject_class->finalize = aux_aac_parse_finalize;
    element_class->change_state = aux_aac_parse_change_state;
    gst_element_class_add_static_pad_template(element_class, &aux_aac_sink_tmpl);
    gst_element_class_add_static_pad_template(element_class, &aux_aac_src_tmpl);
    gst_element_class_set_static_metadata(element_class,
        "Aux AAC Parser", "Codec/Parser/Audio",
        "Embedded ADTS AAC frame parser", "aux");
}

static void aux_aac_parse_init(AuxAacParse* self) {
    self->adapter = g_byte_array_new();
    self->sinkpad = gst_pad_new_from_static_template(&aux_aac_sink_tmpl, "sink");
    gst_pad_set_chain_function(self->sinkpad, aux_aac_parse_chain);
    gst_pad_set_event_function(self->sinkpad, aux_aac_parse_sink_event);
    gst_element_add_pad(GST_ELEMENT(self), self->sinkpad);

    self->srcpad = gst_pad_new_from_static_template(&aux_aac_src_tmpl, "src");
    gst_pad_use_fixed_caps(self->srcpad);
    gst_element_add_pad(GST_ELEMENT(self), self->srcpad);
}

// ── Embedded GstElement: aux_http_src ─────────────────────────────────────
// Connects to the local loopback HTTP stream server and streams the response
// body through coreelements' fdsrc, removing any dependency on souphttpsrc.

typedef struct {
    GstBin parent;
    GstElement* fdsrc;
    gchar* uri;
    int sock_fd;
} AuxHttpSrc;

typedef struct {
    GstBinClass parent_class;
} AuxHttpSrcClass;

static void aux_http_src_uri_handler_init(gpointer g_iface, gpointer iface_data);
static GType aux_http_src_get_type(void);

G_DEFINE_TYPE_WITH_CODE(AuxHttpSrc, aux_http_src, GST_TYPE_BIN,
    G_IMPLEMENT_INTERFACE(GST_TYPE_URI_HANDLER, aux_http_src_uri_handler_init))

static GstStaticPadTemplate aux_http_src_tmpl = GST_STATIC_PAD_TEMPLATE(
    "src",
    GST_PAD_SRC,
    GST_PAD_ALWAYS,
    GST_STATIC_CAPS_ANY
);

static GstURIType aux_http_src_uri_get_type(GType type) {
    return GST_URI_SRC;
}

static const gchar* const* aux_http_src_uri_get_protocols(GType type) {
    static const gchar* protocols[] = {"http", NULL};
    return protocols;
}

static gchar* aux_http_src_uri_get_uri(GstURIHandler* handler) {
    AuxHttpSrc* self = (AuxHttpSrc*)handler;
    GST_OBJECT_LOCK(self);
    gchar* r = g_strdup(self->uri);
    GST_OBJECT_UNLOCK(self);
    return r;
}

static gboolean aux_http_src_uri_set_uri(GstURIHandler* handler, const gchar* uri, GError** error) {
    AuxHttpSrc* self = (AuxHttpSrc*)handler;
    GST_OBJECT_LOCK(self);
    g_free(self->uri);
    self->uri = g_strdup(uri);
    GST_OBJECT_UNLOCK(self);
    return TRUE;
}

static void aux_http_src_uri_handler_init(gpointer g_iface, gpointer iface_data) {
    GstURIHandlerInterface* iface = (GstURIHandlerInterface*)g_iface;
    iface->get_type = aux_http_src_uri_get_type;
    iface->get_protocols = aux_http_src_uri_get_protocols;
    iface->get_uri = aux_http_src_uri_get_uri;
    iface->set_uri = aux_http_src_uri_set_uri;
}

enum {
    AUX_HTTP_PROP_0,
    AUX_HTTP_PROP_URI
};

static int aux_connect_http_stream(const char* uri) {
    if (!uri) return -1;
    const char* p = uri;
    if (strncmp(p, "http://", 7) == 0) p += 7;
    const char* slash = strchr(p, '/');
    const char* path = slash ? slash : "/";
    char hostport[128] = {0};
    size_t hp_len = slash ? (size_t)(slash - p) : strlen(p);
    if (hp_len >= sizeof(hostport)) return -1;
    memcpy(hostport, p, hp_len);

    char host[64] = "127.0.0.1";
    int port = 80;
    char* colon = strchr(hostport, ':');
    if (colon) {
        *colon = '\0';
        snprintf(host, sizeof(host), "%s", hostport);
        port = atoi(colon + 1);
    } else if (hostport[0] != '\0') {
        snprintf(host, sizeof(host), "%s", hostport);
    }
    if (strcmp(host, "localhost") == 0) {
        snprintf(host, sizeof(host), "127.0.0.1");
    }

    int fd = socket(AF_INET, SOCK_STREAM, 0);
    if (fd < 0) return -1;

    struct sockaddr_in sin;
    memset(&sin, 0, sizeof(sin));
    sin.sin_family = AF_INET;
    sin.sin_port = htons((uint16_t)port);
    if (inet_pton(AF_INET, host, &sin.sin_addr) <= 0) {
        close(fd);
        return -1;
    }
    if (connect(fd, (struct sockaddr*)&sin, sizeof(sin)) < 0) {
        close(fd);
        return -1;
    }

    gchar* req = g_strdup_printf(
        "GET %s HTTP/1.0\r\nHost: 127.0.0.1:%d\r\nUser-Agent: aux/2.0\r\nConnection: close\r\n\r\n",
        path, port);
    ssize_t sent = send(fd, req, strlen(req), 0);
    g_free(req);
    if (sent < 0) {
        close(fd);
        return -1;
    }

    char hdr[4096];
    size_t hlen = 0;
    while (hlen < sizeof(hdr) - 1) {
        ssize_t n = recv(fd, &hdr[hlen], 1, 0);
        if (n <= 0) {
            close(fd);
            return -1;
        }
        hlen++;
        if (hlen >= 4 && memcmp(&hdr[hlen - 4], "\r\n\r\n", 4) == 0) {
            hdr[hlen] = '\0';
            if (strstr(hdr, " 200 ") == NULL) {
                close(fd);
                return -1;
            }
            return fd;
        }
    }
    close(fd);
    return -1;
}

static GstStateChangeReturn aux_http_src_change_state(GstElement* element, GstStateChange transition) {
    AuxHttpSrc* self = (AuxHttpSrc*)element;
    if (transition == GST_STATE_CHANGE_READY_TO_PAUSED) {
        GST_OBJECT_LOCK(self);
        gchar* u = g_strdup(self->uri);
        GST_OBJECT_UNLOCK(self);

        int fd = aux_connect_http_stream(u);
        g_free(u);
        if (fd < 0) {
            GST_ELEMENT_ERROR(self, RESOURCE, OPEN_READ, ("Failed to connect to local audio stream"), (NULL));
            return GST_STATE_CHANGE_FAILURE;
        }
        self->sock_fd = fd;
        g_object_set(G_OBJECT(self->fdsrc), "fd", fd, NULL);
    }

    GstStateChangeReturn ret = GST_ELEMENT_CLASS(aux_http_src_parent_class)->change_state(element, transition);

    if (transition == GST_STATE_CHANGE_PAUSED_TO_READY) {
        if (self->sock_fd >= 0) {
            close(self->sock_fd);
            self->sock_fd = -1;
        }
    }
    return ret;
}

static void aux_http_src_set_property(GObject* object, guint prop_id, const GValue* value, GParamSpec* pspec) {
    AuxHttpSrc* self = (AuxHttpSrc*)object;
    if (prop_id == AUX_HTTP_PROP_URI) {
        aux_http_src_uri_set_uri((GstURIHandler*)self, g_value_get_string(value), NULL);
    } else {
        G_OBJECT_WARN_INVALID_PROPERTY_ID(object, prop_id, pspec);
    }
}

static void aux_http_src_get_property(GObject* object, guint prop_id, GValue* value, GParamSpec* pspec) {
    AuxHttpSrc* self = (AuxHttpSrc*)object;
    if (prop_id == AUX_HTTP_PROP_URI) {
        g_value_take_string(value, aux_http_src_uri_get_uri((GstURIHandler*)self));
    } else {
        G_OBJECT_WARN_INVALID_PROPERTY_ID(object, prop_id, pspec);
    }
}

static void aux_http_src_finalize(GObject* object) {
    AuxHttpSrc* self = (AuxHttpSrc*)object;
    if (self->sock_fd >= 0) {
        close(self->sock_fd);
        self->sock_fd = -1;
    }
    g_free(self->uri);
    G_OBJECT_CLASS(aux_http_src_parent_class)->finalize(object);
}

static void aux_http_src_class_init(AuxHttpSrcClass* klass) {
    GObjectClass* gobject_class = G_OBJECT_CLASS(klass);
    GstElementClass* element_class = GST_ELEMENT_CLASS(klass);
    gobject_class->set_property = aux_http_src_set_property;
    gobject_class->get_property = aux_http_src_get_property;
    gobject_class->finalize = aux_http_src_finalize;
    element_class->change_state = aux_http_src_change_state;
    g_object_class_install_property(gobject_class, AUX_HTTP_PROP_URI,
        g_param_spec_string("uri", "URI", "URI", NULL, G_PARAM_READWRITE | G_PARAM_STATIC_STRINGS));
    gst_element_class_add_static_pad_template(element_class, &aux_http_src_tmpl);
    gst_element_class_set_static_metadata(element_class,
        "Aux Loopback HTTP Source", "Source/Network",
        "Embedded HTTP client source", "aux");
}

static void aux_http_src_init(AuxHttpSrc* self) {
    self->sock_fd = -1;
    self->fdsrc = gst_element_factory_make("fdsrc", "inner-fdsrc");
    gst_bin_add(GST_BIN(self), self->fdsrc);
    GstPad* target = gst_element_get_static_pad(self->fdsrc, "src");
    GstPad* ghost = gst_ghost_pad_new("src", target);
    gst_element_add_pad(GST_ELEMENT(self), ghost);
    gst_object_unref(target);
}
// AAC encoder delay: iTunes-encoded AAC starts with 2112 priming samples
// that ADTS has no field to describe, so the decoder plays them and every
// gapless join carries ~48 ms of near-silence. HE-AAC decoders add SBR delay
// on top; that part varies by decoder and is left alone.
#define AUX_AAC_PRIMING 2112

// Only the loopback AAC stream carries iTunes priming; local files and
// start_seg (seek) streams are not trimmed.
gboolean aux_uri_is_whole_track(const gchar* uri) {
    return uri && g_str_has_prefix(uri, "http://127.0.0.1:") && !strstr(uri, "start_seg=");
}

guint64 aux_uri_seek_trim(const gchar* uri) {
    if (!uri) return 0;
    const gchar* p = strstr(uri, "seek_trim=");
    if (!p) return 0;
    return g_ascii_strtoull(p + strlen("seek_trim="), NULL, 10);
}

gboolean aux_uri_is_loopback_stream(const gchar* uri) {
    const gchar* prefix = "http://127.0.0.1:";
    const gchar* p = uri;
    if (!p || strncmp(p, prefix, strlen(prefix)) != 0) return FALSE;
    p += strlen(prefix);
    int port = 0, digits = 0;
    while (g_ascii_isdigit(*p)) {
        port = port * 10 + (*p - '0');
        if (port > 65535) return FALSE;
        p++;
        digits++;
    }
    return digits > 0 && port > 0 && strncmp(p, "/stream/", 8) == 0;
}

static void aux_source_setup(GstElement* playbin, GstElement* src, gpointer data) {
    (void)playbin;
    (void)data;
    GstElementFactory* f = gst_element_get_factory(src);
    if (!f || strcmp(gst_plugin_feature_get_name(f), "souphttpsrc") || !GST_IS_URI_HANDLER(src)) return;
    gchar* uri = gst_uri_handler_get_uri(GST_URI_HANDLER(src));
    if (aux_uri_is_loopback_stream(uri)) g_object_set(src, "timeout", (guint)0, NULL);
    g_free(uri);
}

// on_filter_event moves each whole-track stream's segment start past the
// priming, so the sink drops those samples. Runs on the streaming thread.
static GstPadProbeReturn on_filter_event(GstPad* pad, GstPadProbeInfo* info, gpointer user_data) {
    AuxGstState* st = (AuxGstState*)user_data;
    GstEvent* ev = GST_PAD_PROBE_INFO_EVENT(info);
    if (GST_EVENT_TYPE(ev) == GST_EVENT_STREAM_START) {
        g_mutex_lock(&st->mu);
        st->trim_cur = st->trim_next;
        st->seek_trim_cur = st->seek_trim_next;
        st->trim_next = FALSE;
        st->seek_trim_next = 0;
        g_mutex_unlock(&st->mu);
        return GST_PAD_PROBE_OK;
    }
    if (GST_EVENT_TYPE(ev) != GST_EVENT_SEGMENT)
        return GST_PAD_PROBE_OK;

    const GstSegment* seg = NULL;
    gst_event_parse_segment(ev, &seg);
    // A base of zero is a fresh start (new URI or flush), even for a stream
    // that is not trimmed, such as a seek's start_seg stream.
    if (seg->base == 0) st->trimmed = 0;
    if (!st->trim_cur)
        return GST_PAD_PROBE_OK;
    gint rate = 0;
    GstCaps* caps = gst_pad_get_current_caps(pad);
    if (caps) {
        gst_structure_get_int(gst_caps_get_structure(caps, 0), "rate", &rate);
        gst_caps_unref(caps);
    }
    if (seg->format != GST_FORMAT_TIME || rate <= 0)
        return GST_PAD_PROBE_OK;
    st->trim_cur = FALSE;
    guint64 trim_frames = st->seek_trim_cur ? st->seek_trim_cur : AUX_AAC_PRIMING;
    st->seek_trim_cur = 0;

    GstSegment s2;
    gst_segment_copy_into(seg, &s2);
    guint64 delay = gst_util_uint64_scale_int(trim_frames, GST_SECOND, rate);
    // Upstream places each gapless stream at the untrimmed end of the
    // previous one, so pull it back by everything cut so far.
    s2.base -= MIN(s2.base, st->trimmed);
    st->trimmed += delay;
    s2.start += delay;
    if (s2.position < s2.start) s2.position = s2.start;
    GstEvent* nev = gst_event_new_segment(&s2);
    gst_event_set_seqnum(nev, gst_event_get_seqnum(ev));
    gst_event_unref(ev);
    GST_PAD_PROBE_INFO_DATA(info) = nev;
    return GST_PAD_PROBE_OK;
}

static void on_about_to_finish(GstElement* playbin, gpointer user_data) {
    AuxGstState* st = (AuxGstState*)user_data;
    if (!st) return;
    gchar* uri = NULL;
    g_mutex_lock(&st->mu);
    AuxMix *mix = st->mix;
    gboolean claimed = FALSE;
    if (mix) uri = aux_mix_next(mix, &claimed);
    if (!claimed) {
        uri = g_steal_pointer(&st->next_uri);
        if (uri) {
            g_free(st->taken_uri);
            st->taken_uri = g_strdup(uri);
        }
    }
    gboolean ordinary = !claimed || !aux_mix_exact(mix);
    if (ordinary && uri) st->trim_next = aux_uri_is_whole_track(uri);
    g_mutex_unlock(&st->mu);
    if (!uri) return;

    g_object_set(G_OBJECT(playbin), "uri", uri, NULL);
    if (ordinary) {
        GstStructure* s = gst_structure_new("aux-about-to-finish",
            "uri", G_TYPE_STRING, uri, NULL);
        gst_element_post_message(playbin, gst_message_new_application(GST_OBJECT(playbin), s));
    }
    if (claimed) aux_mix_assigned(mix);
    g_free(uri);
}

static AuxGstState* aux_gst_state_new(void) {
    AuxGstState* st = g_new0(AuxGstState, 1);
    g_mutex_init(&st->mu);
    return st;
}

static int aux_gst_state_withdraw_next_uri(AuxGstState* st, const char* uri) {
    if (!st || !uri) return 0;
    g_mutex_lock(&st->mu);
    int not_taken = 1;
    if (st->taken_uri && strcmp(st->taken_uri, uri) == 0) not_taken = 0;
    else {
        if (st->next_uri && strcmp(st->next_uri, uri) == 0) {
            g_free(st->next_uri);
            st->next_uri = NULL;
        }
        if (st->mix && !aux_mix_withdraw_next_uri(st->mix, uri)) not_taken = 0;
    }
    g_mutex_unlock(&st->mu);
    return not_taken;
}

static void aux_gst_state_clear_taken_uri(AuxGstState* st) {
    if (!st) return;
    g_mutex_lock(&st->mu);
    g_free(st->taken_uri);
    st->taken_uri = NULL;
    g_mutex_unlock(&st->mu);
}

static void aux_gst_state_set_next_uri(AuxGstState* st, const char* uri) {
    if (!st) return;
    g_mutex_lock(&st->mu);
    if (st->mix && aux_mix_live(st->mix)) aux_mix_set_next(st->mix, uri);
    else {
        g_free(st->next_uri);
        st->next_uri = g_strdup(uri);
    }
    g_mutex_unlock(&st->mu);
}

static void aux_gst_state_free(AuxGstState* st) {
    if (!st) return;
    g_mutex_lock(&st->mu);
    g_free(st->next_uri);
    st->next_uri = NULL;
    g_free(st->taken_uri);
    st->taken_uri = NULL;
    g_mutex_unlock(&st->mu);
    if (st->filter_pad) gst_object_unref(st->filter_pad);
    g_mutex_clear(&st->mu);
    g_free(st);
}
static void aux_gst_init(void) {
    if (!gst_is_initialized())
        gst_init(NULL, NULL);
    // Register embedded fallback elements with rank MARGINAL + 1 so system
    // plugins (if installed) are used first, and our embedded implementations
    // seamlessly take over when gst-plugins-good (souphttpsrc / aacparse) is absent.
    gst_element_register(NULL, "auxaacparse", GST_RANK_MARGINAL + 1, aux_aac_parse_get_type());
    gst_element_register(NULL, "auxhttpsrc", GST_RANK_MARGINAL + 1, aux_http_src_get_type());
}

static int aux_gst_has_element(const char* name) {
    GstElementFactory* f = gst_element_factory_find(name);
    if (f) {
        gst_object_unref(f);
        return 1;
    }
    return 0;
}

static void aux_gst_set_element_rank(const char* name, int rank) {
    GstElementFactory* f = gst_element_factory_find(name);
    if (f) {
        gst_plugin_feature_set_rank(GST_PLUGIN_FEATURE(f), (guint)rank);
        gst_object_unref(f);
    }
}

static int aux_gst_has_aac_decoder(void) {
    const char* candidates[] = {"avdec_aac", "faad", "fdkaacdec", NULL};
    for (int i = 0; candidates[i] != NULL; i++) {
        if (aux_gst_has_element(candidates[i])) {
            return 1;
        }
    }
    return 0;
}

// on_filter_buffer applies the built-in 10-band biquad equalizer when
// gstreamer1.0-plugins-good's equalizer-10bands is not installed.
static GstPadProbeReturn on_filter_buffer(GstPad* pad, GstPadProbeInfo* info, gpointer user_data) {
    AuxGstState* st = (AuxGstState*)user_data;
    GstBuffer* buf = GST_PAD_PROBE_INFO_BUFFER(info);
    if (!buf) return GST_PAD_PROBE_OK;

    gint rate = 0, channels = 0;
    const gchar* fmt = NULL;
    GstCaps* caps = gst_pad_get_current_caps(pad);
    if (caps) {
        GstStructure* s = gst_caps_get_structure(caps, 0);
        gst_structure_get_int(s, "rate", &rate);
        gst_structure_get_int(s, "channels", &channels);
        fmt = gst_structure_get_string(s, "format");
        gst_caps_unref(caps);
    }
    if (rate <= 0 || channels <= 0 || channels > 2 || !fmt)
        return GST_PAD_PROBE_OK;

    g_mutex_lock(&st->mu);
    if (st->eq_ver != st->eq_seen || st->eq_rate != rate) {
        for (int b = 0; b < AUX_EQ_BANDS; b++) {
            aux_biquad_design(&st->eq_bank[b], (double)rate, aux_eq_freqs[b], st->eq_gains[b]);
        }
        st->eq_seen = st->eq_ver;
        st->eq_rate = rate;
    }
    gboolean any_active = FALSE;
    for (int b = 0; b < AUX_EQ_BANDS; b++) {
        if (st->eq_bank[b].active) {
            any_active = TRUE;
            break;
        }
    }
    if (!any_active) {
        g_mutex_unlock(&st->mu);
        return GST_PAD_PROBE_OK;
    }

    buf = gst_buffer_make_writable(buf);
    GST_PAD_PROBE_INFO_DATA(info) = buf;
    GstMapInfo map;
    if (gst_buffer_map(buf, &map, GST_MAP_READWRITE)) {
        if (strcmp(fmt, "S16LE") == 0) {
            gint16* samples = (gint16*)map.data;
            size_t frames = map.size / (sizeof(gint16) * (size_t)channels);
            for (size_t f = 0; f < frames; f++) {
                for (int c = 0; c < channels; c++) {
                    double x = (double)samples[f * (size_t)channels + (size_t)c];
                    for (int b = 0; b < AUX_EQ_BANDS; b++) {
                        if (st->eq_bank[b].active) x = aux_biquad_run(&st->eq_bank[b], x, c);
                    }
                    if (x > 32767.0) x = 32767.0;
                    if (x < -32768.0) x = -32768.0;
                    samples[f * (size_t)channels + (size_t)c] = (gint16)x;
                }
            }
        } else if (strcmp(fmt, "F32LE") == 0) {
            gfloat* samples = (gfloat*)map.data;
            size_t frames = map.size / (sizeof(gfloat) * (size_t)channels);
            for (size_t f = 0; f < frames; f++) {
                for (int c = 0; c < channels; c++) {
                    double x = (double)samples[f * (size_t)channels + (size_t)c];
                    for (int b = 0; b < AUX_EQ_BANDS; b++) {
                        if (st->eq_bank[b].active) x = aux_biquad_run(&st->eq_bank[b], x, c);
                    }
                    if (x > 1.0) x = 1.0;
                    if (x < -1.0) x = -1.0;
                    samples[f * (size_t)channels + (size_t)c] = (gfloat)x;
                }
            }
        }
        gst_buffer_unmap(buf, &map);
    }
    g_mutex_unlock(&st->mu);
    return GST_PAD_PROBE_OK;
}

// aux_gst_new creates a playbin3 pipeline, falling back to playbin, and
// attaches a 10-band equalizer audio-filter when gstreamer1.0-plugins-good is
// installed (an identity filter with embedded biquad DSP otherwise, to carry
// both the priming trim and the 10-band EQ).
static GstElement* aux_gst_new(GstElement** eqOut, AuxGstState* st) {
    GstElement* p = gst_element_factory_make("playbin3", "aux-audio");
    if (!p) p = gst_element_factory_make("playbin", "aux-audio");
    if (p) {
        g_signal_connect(p, "about-to-finish", G_CALLBACK(on_about_to_finish), (gpointer)st);
        if (g_signal_lookup("source-setup", G_OBJECT_TYPE(p)))
            g_signal_connect(p, "source-setup", G_CALLBACK(aux_source_setup), NULL);
        const char* null_env = getenv("AUX_NULL_AUDIO");
        if (null_env && strcmp(null_env, "1") == 0) {
            GstElement* fake = gst_element_factory_make("fakesink", "aux-nullsink");
            if (fake) {
                g_object_set(G_OBJECT(fake), "sync", (gboolean)TRUE, NULL);
                g_object_set(G_OBJECT(p), "audio-sink", fake, NULL);
            }
        } else if (!aux_gst_has_element("autoaudiosink")) {
            // autoaudiosink ships in gst-plugins-good (libgstautodetect). When
            // it is absent, explicitly select pipewiresink, pulsesink, or
            // alsasink (which ships in gst-plugins-base).
            const char* sinks[] = {"pipewiresink", "pulsesink", "alsasink", NULL};
            for (int i = 0; sinks[i] != NULL; i++) {
                GstElement* sink = gst_element_factory_make(sinks[i], "aux-sink");
                if (sink) {
                    g_object_set(G_OBJECT(p), "audio-sink", sink, NULL);
                    break;
                }
            }
        }
        GstElement* filter = NULL;
        if (eqOut) {
            filter = gst_element_factory_make("equalizer-10bands", "aux-eq");
            *eqOut = filter;
        }
        // When equalizer-10bands is unavailable, identity carries both the
        // priming trim event probe and the embedded 10-band biquad buffer probe.
        gboolean use_embedded_eq = (filter == NULL);
        if (!filter) filter = gst_element_factory_make("identity", "aux-filter");
        if (filter) {
            GstElement* audio_filter = filter;
            GstElement* conv = gst_element_factory_make("audioconvert", "aux-audioconvert");
            GstElement* cf = conv ? gst_element_factory_make("capsfilter", "aux-capsfilter") : NULL;
            GstElement* layout_cf = cf ? gst_element_factory_make("capsfilter", "aux-layoutfilter") : NULL;
            GstElement* bin = (conv && cf && layout_cf) ? gst_bin_new("aux-audio-filter") : NULL;
            if (!bin) {
                gst_clear_object(&conv);
                gst_clear_object(&cf);
                gst_clear_object(&layout_cf);
            } else {
                GstCaps* caps = gst_caps_new_simple("audio/x-raw",
                    "format", G_TYPE_STRING, "F32LE", "layout", G_TYPE_STRING, "interleaved", NULL);
                gboolean ok = caps != NULL;
                if (caps) {
                    g_object_set(G_OBJECT(cf), "caps", caps, NULL);
                    gst_caps_unref(caps);
                }
                GstCaps* layout_caps = gst_caps_new_simple("audio/x-raw",
                    "layout", G_TYPE_STRING, "interleaved", NULL);
                ok = ok && layout_caps != NULL;
                if (layout_caps) {
                    g_object_set(G_OBJECT(layout_cf), "caps", layout_caps, NULL);
                    gst_caps_unref(layout_caps);
                }
                GstPad* ghost_sink = NULL;
                GstPad* ghost_src = NULL;
                gboolean added = FALSE;
                gboolean sink_added = FALSE;
                gboolean src_added = FALSE;
                if (ok) {
                    gst_object_ref(conv);
                    gst_object_ref(cf);
                    gst_object_ref(layout_cf);
                    gst_object_ref(filter);
                    gst_bin_add_many(GST_BIN(bin), layout_cf, conv, cf, filter, NULL);
                    added = TRUE;
                    ok = gst_element_link_many(layout_cf, conv, cf, filter, NULL);
                }
                if (ok) {
                    GstPad* target_sink = gst_element_get_static_pad(layout_cf, "sink");
                    if (target_sink) {
                        ghost_sink = gst_ghost_pad_new("sink", target_sink);
                        gst_object_unref(target_sink);
                    }
                    GstPad* filter_src = gst_element_get_static_pad(filter, "src");
                    if (filter_src) {
                        ghost_src = gst_ghost_pad_new("src", filter_src);
                        gst_object_unref(filter_src);
                    }
                    ok = ghost_sink && ghost_src;
                }
                if (ok) {
                    sink_added = gst_element_add_pad(bin, ghost_sink);
                    src_added = sink_added && gst_element_add_pad(bin, ghost_src);
                    ok = sink_added && src_added;
                }
                if (ok) {
                    gst_object_unref(conv);
                    gst_object_unref(cf);
                    gst_object_unref(layout_cf);
                    gst_object_unref(filter);
                    audio_filter = bin;
                } else {
                    if (ghost_sink && !sink_added) gst_object_unref(ghost_sink);
                    if (ghost_src && !src_added) gst_object_unref(ghost_src);
                    if (added) gst_bin_remove_many(GST_BIN(bin), layout_cf, conv, cf, filter, NULL);
                    gst_clear_object(&bin);
                    gst_clear_object(&conv);
                    gst_clear_object(&cf);
                    gst_clear_object(&layout_cf);
                }
            }
            g_object_set(G_OBJECT(p), "audio-filter", audio_filter, NULL);
            GstPad* sp = gst_element_get_static_pad(audio_filter, "sink");
            if (sp) {
                st->filter_pad = gst_object_ref(sp);
                st->mode_probe = gst_pad_add_probe(sp, GST_PAD_PROBE_TYPE_EVENT_DOWNSTREAM, on_filter_event, st, NULL);
                gst_object_unref(sp);
            }
            if (use_embedded_eq) {
                GstPad* fsp = gst_element_get_static_pad(filter, "sink");
                if (fsp) {
                    gst_pad_add_probe(fsp, GST_PAD_PROBE_TYPE_BUFFER, on_filter_buffer, st, NULL);
                    gst_object_unref(fsp);
                }
            }
        }
    }
    return p;
}

static void aux_gst_set_eq_band(GstElement* eq, AuxGstState* st, gint idx, gdouble gain) {
    if (idx < 0 || idx >= AUX_EQ_BANDS) return;
    if (gain < -24.0) gain = -24.0;
    if (gain > 12.0) gain = 12.0;
    if (st) {
        g_mutex_lock(&st->mu);
        st->eq_gains[idx] = gain;
        st->eq_ver++;
        g_mutex_unlock(&st->mu);
    }
    if (eq) {
        char prop[8];
        g_snprintf(prop, sizeof(prop), "band%d", idx);
        g_object_set(G_OBJECT(eq), prop, gain, NULL);
    }
}

static gboolean aux_gst_autoplugs(const gchar *name) {
    GstElementFactory *f = gst_element_factory_find(name);
    if (!f) return FALSE;
    gboolean ok = gst_plugin_feature_get_rank(GST_PLUGIN_FEATURE(f)) >= GST_RANK_MARGINAL;
    gst_object_unref(f);
    return ok;
}

static gboolean aux_gst_mix_capable(GstElement *p, AuxGstState *st) {
    return st->filter_pad && !strcmp(gst_plugin_feature_get_name(gst_element_get_factory(p)), "playbin3") &&
        aux_gst_has_element("urisourcebin") && aux_gst_has_element("parsebin") &&
        aux_gst_autoplugs("auxaacparse") && aux_gst_autoplugs("wavparse") && aux_gst_has_element("audioconvert") && aux_gst_has_element("capsfilter") &&
        (aux_gst_autoplugs("avdec_aac") || aux_gst_autoplugs("faad") || aux_gst_autoplugs("fdkaacdec"));
}

static void aux_gst_mix_mode(GstElement *p, AuxGstState *st, AuxMix *next) {
    g_mutex_lock(&st->mu);
    AuxMix *old = st->mix;
    st->mix = next;
    g_mutex_unlock(&st->mu);
    if (!old && !next) return;
    gst_pad_remove_probe(st->filter_pad, st->mode_probe);
    if (old) { aux_mix_disconnect(old, p); aux_mix_unref(old); }
    st->mode_probe = next ? aux_mix_install(next, p, st->filter_pad) : 0;
    if (!st->mode_probe)
        st->mode_probe = gst_pad_add_probe(st->filter_pad, GST_PAD_PROBE_TYPE_EVENT_DOWNSTREAM, on_filter_event, st, NULL);
}

static void aux_gst_seek_mode(AuxGstState *st) {
    aux_mix_quiesce(st->mix);
    gst_pad_remove_probe(st->filter_pad, st->mode_probe);
    st->mode_probe = gst_pad_add_probe(st->filter_pad, GST_PAD_PROBE_TYPE_EVENT_DOWNSTREAM, on_filter_event, st, NULL);
}

static void aux_gst_clear_bus(GstElement *p) {
    GstBus *bus = gst_element_get_bus(p);
    gst_bus_set_flushing(bus, TRUE);
    gst_bus_set_flushing(bus, FALSE);
    gst_object_unref(bus);
}

static void aux_gst_set_uri(GstElement* p, AuxGstState* st, const char* uri, AuxMix *next) {
    // Use READY (not NULL) to release the current media while keeping the
    // pipeline and its PipeWire/PulseAudio connection alive. Going to NULL
    // would tear down the audio sink and create a new OS-level player entry
    // on every track change, causing dozens of stale entries in notification
    // centres that track MPRIS/PipeWire streams.
    if (!next && (st->stopped_exact || (st->mix && aux_mix_exact(st->mix)))) next = aux_mix_new(0, uri);
    st->stopped_exact = FALSE;
    if (st->mix) aux_mix_reset(st->mix, p, GST_STATE_READY);
    else gst_element_set_state(p, GST_STATE_READY);
    aux_gst_clear_bus(p);
    if (st->mix || next) {
        aux_gst_mix_mode(p, st, next);
    }
    g_mutex_lock(&st->mu);
    g_free(st->taken_uri);
    st->taken_uri = NULL;
    st->trim_next = aux_uri_is_whole_track(uri);
    st->seek_trim_next = aux_uri_seek_trim(uri);
    if (st->seek_trim_next) st->trim_next = TRUE;
    g_mutex_unlock(&st->mu);
    g_object_set(G_OBJECT(p), "uri", uri, NULL);
}

static void aux_gst_play(GstElement* p)  { gst_element_set_state(p, GST_STATE_PLAYING); }
static void aux_gst_pause(GstElement* p) { gst_element_set_state(p, GST_STATE_PAUSED);  }
static void aux_gst_stop(GstElement* p)  { gst_element_set_state(p, GST_STATE_NULL);    }

static void aux_gst_seek(GstElement* p, gint64 pos_ns) {
    gst_element_seek_simple(p, GST_FORMAT_TIME,
        (GstSeekFlags)(GST_SEEK_FLAG_FLUSH | GST_SEEK_FLAG_KEY_UNIT), pos_ns);
}

static void aux_gst_set_volume(GstElement* p, gdouble v) {
    g_object_set(G_OBJECT(p), "volume", v, NULL);
}

static gint64 aux_gst_position(GstElement* p) {
    gint64 v = GST_CLOCK_TIME_NONE;
    gst_element_query_position(p, GST_FORMAT_TIME, &v);
    return v;
}

static gint64 aux_gst_duration(GstElement* p) {
    gint64 v = GST_CLOCK_TIME_NONE;
    gst_element_query_duration(p, GST_FORMAT_TIME, &v);
    return v;
}

// aux_gst_pop_bus pops one message from the pipeline bus.
// Returns the GstMessageType (0 = no message).
// For ERROR or APPLICATION messages, *strOut is set to a g_strdup'd string (caller frees).
typedef struct { guint64 epoch, generation, child, serial, source, running; guint role; } MixBoundary;
static gint aux_gst_pop_bus(GstElement* p, gchar** strOut, MixBoundary *boundary) {
    GstBus* bus = gst_element_get_bus(p);
    if (!bus) return 0;
    GstMessage* msg = gst_bus_pop(bus);
    gst_object_unref(bus);
    if (!msg) return 0;
    gint t = (gint)GST_MESSAGE_TYPE(msg);
    if (t == (gint)GST_MESSAGE_STREAM_START) {
        if (GST_MESSAGE_SRC(msg) != GST_OBJECT(p)) {
            t = -1; // ignore internal child element stream-start
        }
    } else if (t == (gint)GST_MESSAGE_APPLICATION && strOut) {
        const GstStructure* s = gst_message_get_structure(msg);
        if (s && gst_structure_has_name(s, "aux-mix-boundary")) {
            gst_structure_get_uint64(s, "epoch", &boundary->epoch);
            gst_structure_get_uint64(s, "child", &boundary->child);
            gst_structure_get_uint64(s, "serial", &boundary->serial);
            gst_structure_get_uint64(s, "generation", &boundary->generation);
            gst_structure_get_uint64(s, "source", &boundary->source);
            gst_structure_get_uint64(s, "running", &boundary->running);
            gst_structure_get_uint(s, "role", &boundary->role);
            *strOut = g_strdup(gst_structure_get_string(s, "uri"));
        } else if (s && gst_structure_has_name(s, "aux-about-to-finish")) {
            const gchar* u = gst_structure_get_string(s, "uri");
            if (u) *strOut = g_strdup(u);
        } else {
            t = -1;
        }
    } else if (t == (gint)GST_MESSAGE_ERROR && strOut) {
        GError* e = NULL;
        gchar* dbg = NULL;
        gst_message_parse_error(msg, &e, &dbg);
        if (e) {
            if (dbg && dbg[0] != '\0') {
                *strOut = g_strdup_printf("%s [%s]", e->message, dbg);
            } else {
                *strOut = g_strdup(e->message);
            }
            g_error_free(e);
        }
        g_free(dbg);
    }
    gst_message_unref(msg);
    return t;
}

static void aux_gst_free(gchar* s) { g_free(s); }

static void aux_gst_destroy(GstElement* p) {
    gst_element_set_state(p, GST_STATE_NULL);
    gst_object_unref(p);
}
*/
import "C"

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

const aacDecoderHelp = "install gstreamer1.0-libav or gstreamer1.0-plugins-bad (Debian/Ubuntu) / gst-libav or gst-plugins-bad (Arch/Fedora)"

var once sync.Once

// Player wraps a GStreamer playbin3 pipeline for URI-based audio playback.
type Player struct {
	mu             sync.Mutex
	pipeline       *C.GstElement
	eq             *C.GstElement
	st             *C.AuxGstState
	staging        sync.RWMutex
	mix            atomic.Pointer[mixSession]
	mixCapable     bool
	lastGeneration uint64
	onBoundary     func(AutoMixBoundary)
	committedURI   string
	primaryPending bool
	onEOS          func()
	onError        func(error)
	onStreamStart  func(string)
	stop           chan struct{}
	destroy        sync.Once
	wg             sync.WaitGroup
}

// New initialises GStreamer once and returns a ready Player.
func New() (*Player, error) {
	once.Do(func() { C.aux_gst_init() })
	st := C.aux_gst_state_new()
	p := &Player{
		st:   st,
		stop: make(chan struct{}),
	}

	var eq *C.GstElement
	pl := C.aux_gst_new(&eq, st) //nolint:gocritic // CGO wrapper triggers false-positive dupSubExpr
	if pl == nil {
		C.aux_gst_state_free(st)
		return nil, fmt.Errorf("gst: playbin3/playbin element unavailable — is gstreamer1.0-plugins-base installed?")
	}
	p.pipeline = pl
	p.eq = eq
	p.mixCapable = C.aux_gst_mix_capable(pl, st) != 0
	p.wg.Add(1)
	go p.busLoop()
	return p, nil
}

// EnsureAACDecoder verifies that a GStreamer AAC decoder plugin (avdec_aac,
// faad, or fdkaacdec) is installed for Apple Music AAC streaming. HTTP source
// handling and ADTS frame parsing have embedded fallbacks (auxhttpsrc and
// auxaacparse) so gstreamer1.0-plugins-good is not required.
func EnsureAACDecoder() error {
	once.Do(func() { C.aux_gst_init() })
	if C.aux_gst_has_aac_decoder() == 0 {
		return fmt.Errorf("gst: no GStreamer AAC decoder plugin found — %s", aacDecoderHelp)
	}
	return nil
}

func setElementRank(name string, rank int) {
	once.Do(func() { C.aux_gst_init() })
	cs := C.CString(name)
	defer C.free(unsafe.Pointer(cs))
	C.aux_gst_set_element_rank(cs, C.int(rank))
}

func uriIsWholeTrack(uri string) bool {
	cs := C.CString(uri)
	defer C.free(unsafe.Pointer(cs))
	return C.aux_uri_is_whole_track(cs) != 0
}

func uriIsLoopbackStream(uri string) bool {
	cs := C.CString(uri)
	defer C.free(unsafe.Pointer(cs))
	return C.aux_uri_is_loopback_stream(cs) != 0
}

// OnEOS registers a callback fired (in a goroutine) when the stream ends.
func (p *Player) OnEOS(fn func()) {
	p.mu.Lock()
	p.onEOS = fn
	p.mu.Unlock()
}

// OnError registers a callback fired (in a goroutine) on pipeline error.
func (p *Player) OnError(fn func(error)) {
	p.mu.Lock()
	p.onError = fn
	p.mu.Unlock()
}

// OnStreamStart registers a callback fired (in a goroutine) with the URI of the
// gaplessly queued track when it begins playing.
func (p *Player) OnStreamStart(fn func(string)) {
	p.mu.Lock()
	p.onStreamStart = fn
	p.mu.Unlock()
}

// SetNextURI pre-stages the next URI to be handed to playbin on about-to-finish
// for gapless track transitions. Pass "" to clear any staged URI.
func (p *Player) SetNextURI(uri string) {
	var cs *C.char
	if uri != "" {
		cs = C.CString(uri)
		defer C.free(unsafe.Pointer(cs))
	}
	p.mu.Lock()
	if p.st != nil {
		C.aux_gst_state_set_next_uri(p.st, cs)
	}
	p.mu.Unlock()
}

func (p *Player) WithdrawNextURI(uri string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.st == nil || uri == "" || p.committedURI == uri {
		return false
	}
	cs := C.CString(uri)
	defer C.free(unsafe.Pointer(cs))
	return C.aux_gst_state_withdraw_next_uri(p.st, cs) != 0
}

// PlayURI loads the given URI (https:// or file://) and starts playback.
func (p *Player) PlayURI(uri string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.st != nil {
		p.openLocked(uri, 0)
	}
}

func (p *Player) PlayAutoMixA(uri string, generation uint64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.mixCapable && p.st != nil && generation != 0 && wholeMixURI(uri) && p.openLocked(uri, generation)
}

func (p *Player) retireMixLocked() {
	p.mix.Store(nil)
	if p.st.mix != nil {
		C.aux_mix_cancel(p.st.mix, 0)
	}
}

func seekTrimValue(uri string) (int64, bool) {
	_, rest, ok := strings.Cut(uri, "seek_trim=")
	if !ok {
		return 0, false
	}
	end := strings.Index(rest, "&")
	if end >= 0 {
		rest = rest[:end]
	}
	var value int64
	if _, err := fmt.Sscan(rest, &value); err != nil || value <= 0 {
		return 0, false
	}
	return value, true
}

// PlaySeekLine opens an ordinary precise line stream. When paused is true the
// pipeline stays in READY, so no sample reaches the sink until Play.
func (p *Player) PlaySeekLine(uri string, paused bool) bool {
	if _, ok := seekTrimValue(uri); !ok {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.st != nil && p.openLockedPaused(uri, 0, paused)
}

// PlaySeekLineAutoMixA opens a precise AutoMix A stream with the trim carried
// in the URI. When paused is true the pipeline stays in READY.
func (p *Player) PlaySeekLineAutoMixA(uri string, generation uint64, paused bool) bool {
	if _, ok := seekTrimValue(uri); !ok {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.mixCapable && p.st != nil && generation != 0 && wholeMixURI(uri) && p.openLockedPaused(uri, generation, paused)
}

func (p *Player) openLocked(uri string, generation uint64) bool {
	return p.openLockedPaused(uri, generation, false)
}

func (p *Player) openLockedPaused(uri string, generation uint64, paused bool) bool {
	cs := C.CString(uri)
	defer C.free(unsafe.Pointer(cs))
	p.staging.Lock()
	if generation != 0 && generation <= p.lastGeneration {
		p.staging.Unlock()
		return false
	}
	p.retireMixLocked()
	var native *C.AuxMix
	if generation != 0 {
		p.lastGeneration = generation
		native = C.aux_mix_new(C.guint64(generation), cs)
	}
	p.staging.Unlock()
	C.aux_gst_state_set_next_uri(p.st, nil)
	p.committedURI = ""
	p.primaryPending = generation == 0
	C.aux_gst_set_uri(p.pipeline, p.st, cs, native)
	if native != nil {
		p.mix.Store(&mixSession{epoch: generation, owner: generation, native: native})
	}
	if !paused {
		C.aux_gst_play(p.pipeline)
	}
	return true
}

// Play resumes a paused pipeline.
func (p *Player) Play() {
	p.mu.Lock()
	C.aux_gst_play(p.pipeline)
	p.mu.Unlock()
}

// Pause pauses the pipeline.
func (p *Player) Pause() {
	p.mu.Lock()
	C.aux_gst_pause(p.pipeline)
	p.mu.Unlock()
}

// Stop resets the pipeline to NULL state, releasing network connections.
func (p *Player) Stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.st != nil {
		p.stopLocked()
	}
}

func (p *Player) StopAutoMix(generation uint64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s := p.mix.Load(); s == nil || generation == 0 || C.aux_mix_cancel(s.native, C.guint64(generation)) == 0 {
		return false
	}
	p.stopLocked()
	return true
}

func (p *Player) stopLocked() {
	p.staging.Lock()
	if p.mix.Load() != nil {
		p.st.stopped_exact = 1
	}
	p.retireMixLocked()
	p.staging.Unlock()
	C.aux_gst_state_set_next_uri(p.st, nil)
	C.aux_gst_state_clear_taken_uri(p.st)
	p.committedURI = ""
	p.primaryPending = false
	if p.st.mix != nil {
		C.aux_mix_reset(p.st.mix, p.pipeline, C.GST_STATE_NULL)
	} else {
		C.aux_gst_stop(p.pipeline)
	}
	C.aux_gst_mix_mode(p.pipeline, p.st, nil)
}

// Seek seeks to the given position within the current stream.
func (p *Player) Seek(pos time.Duration) {
	p.mu.Lock()
	if p.mix.Load() != nil {
		p.staging.Lock()
		p.retireMixLocked()
		p.staging.Unlock()
		C.aux_gst_state_set_next_uri(p.st, nil)
		p.primaryPending = false
		C.aux_gst_seek_mode(p.st)
		C.aux_gst_clear_bus(p.pipeline)
	}
	C.aux_gst_seek(p.pipeline, C.gint64(pos.Nanoseconds()))
	p.mu.Unlock()
}

// SetVolume sets playback volume in [0.0, 1.0].
func (p *Player) SetVolume(v float64) {
	p.mu.Lock()
	C.aux_gst_set_volume(p.pipeline, C.gdouble(v))
	p.mu.Unlock()
}

// SetEqualizer sets the 10-band equalizer gains in dB (clamped to [-24, +12]).
// Pass nil or an empty slice to reset all 10 bands to 0 dB.
func (p *Player) SetEqualizer(gains []float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range 10 {
		gain := 0.0
		if i < len(gains) {
			gain = gains[i]
		}
		C.aux_gst_set_eq_band(p.eq, p.st, C.gint(i), C.gdouble(gain))
	}
}

// Position returns the current playback position (0 if unknown).
func (p *Player) Position() time.Duration {
	p.mu.Lock()
	ns := int64(C.aux_gst_position(p.pipeline))
	p.mu.Unlock()
	if ns < 0 {
		return 0
	}
	return time.Duration(ns)
}

// Duration returns total stream duration (0 if unknown or live).
func (p *Player) Duration() time.Duration {
	p.mu.Lock()
	ns := int64(C.aux_gst_duration(p.pipeline))
	p.mu.Unlock()
	if ns < 0 {
		return 0
	}
	return time.Duration(ns)
}

// Destroy shuts down the bus poller and frees the GStreamer pipeline.
func (p *Player) Destroy() {
	p.destroy.Do(func() {
		close(p.stop)
		p.wg.Wait()
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.st.mix != nil {
			p.stopLocked()
		}
		C.aux_gst_destroy(p.pipeline)
		p.pipeline = nil
		p.staging.Lock()
		C.aux_gst_state_free(p.st)
		p.st = nil
		p.staging.Unlock()
	})
}

func (p *Player) busLoop() {
	defer p.wg.Done()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-p.stop:
			return
		case <-tick.C:
			p.drainBus()
		}
	}
}

func (p *Player) drainBus() {
	for {
		p.mu.Lock()
		s := p.mix.Load()
		more, callback := p.popLocked(s)
		p.mu.Unlock()
		if !more {
			return
		}
		if callback == nil {
			continue
		}
		if s == nil {
			go callback()
			continue
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			if p.mix.Load() == s {
				callback()
			}
		}()
		select {
		case <-done:
		case <-p.stop:
			return
		}
	}
}

func (p *Player) popLocked(session *mixSession) (bool, func()) {
	var str *C.gchar
	var event C.MixBoundary
	t := C.aux_gst_pop_bus(p.pipeline, &str, &event) //nolint:gocritic
	var value string
	if str != nil {
		value = C.GoString((*C.char)(unsafe.Pointer(str)))
		C.aux_gst_free(str)
	}
	switch C.GstMessageType(t) {
	case C.GST_MESSAGE_APPLICATION:
		if event.epoch != 0 {
			if session == nil || session.epoch != uint64(event.epoch) || C.aux_mix_live(session.native) == 0 ||
				!session.advance(uint64(event.serial), uint64(event.generation), uint64(event.child), AutoMixRole(event.role)) {
				break
			}
			if value != "" {
				if cb := p.onStreamStart; cb != nil {
					return true, func() { cb(value) }
				}
			} else if cb := p.onBoundary; cb != nil {
				b := AutoMixBoundary{uint64(event.generation), AutoMixRole(event.role), int64(event.source), time.Duration(event.running)}
				return true, func() { cb(b) }
			}
		} else if session == nil {
			p.committedURI = value
		}
	case C.GST_MESSAGE_STREAM_START:
		if session == nil && p.primaryPending {
			p.primaryPending = false
			break
		}
		if session == nil && p.committedURI != "" {
			uri := p.committedURI
			if cb := p.onStreamStart; cb != nil {
				return true, func() {
					cb(uri)
					p.mu.Lock()
					if p.committedURI == uri {
						p.committedURI = ""
						if p.st != nil {
							C.aux_gst_state_clear_taken_uri(p.st)
						}
					}
					p.mu.Unlock()
				}
			}
			p.committedURI = ""
			C.aux_gst_state_clear_taken_uri(p.st)
		}
	case C.GST_MESSAGE_EOS:
		if session != nil {
			C.aux_mix_cancel(session.native, 0)
		}
		return true, p.onEOS
	case C.GST_MESSAGE_ERROR:
		if session != nil {
			C.aux_mix_cancel(session.native, 0)
		}
		if strings.Contains(value, "No suitable plugins found") || strings.Contains(value, "missing a plug-in") {
			value = fmt.Sprintf("%s (%s)", value, aacDecoderHelp)
		}
		if cb := p.onError; cb != nil {
			return true, func() { cb(fmt.Errorf("gst: %s", value)) }
		}
	}
	return t != 0, nil
}
