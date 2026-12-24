package web

import "net/http"

// deviceView is the page on which a person approves a "pubpkg login".
type deviceView struct {
	// Code is the request being decided; empty asks for one.
	Code, Client string
	// Lifetime is how long the token will last, in words.
	Lifetime string
	// Done says that the decision is made.
	Done bool
}

func (w *Web) devicePage(rw http.ResponseWriter, r *http.Request) {
	by, sess, ok := w.session(rw, r)
	if !ok {
		return
	}
	v := view{Title: "Sign in a command-line tool", User: &by.User, CSRF: sess.CSRF, D: deviceView{}}
	switch r.URL.Query().Get("done") {
	case "approved":
		v.Notice, v.D = "Approved. The command is signed in; it may take a few seconds to notice.", deviceView{Done: true}
		w.render(rw, r, http.StatusOK, "device", v)
		return
	case "denied":
		v.Notice, v.D = "Denied. The command gets nothing.", deviceView{Done: true}
		w.render(rw, r, http.StatusOK, "device", v)
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		w.render(rw, r, http.StatusOK, "device", v)
		return
	}
	d, err := w.Manage.DeviceRequest(r.Context(), code)
	if err != nil {
		text, status, ok := message(err)
		if !ok {
			w.fail(rw, r, err)
			return
		}
		v.Error = text
		w.render(rw, r, status, "device", v)
		return
	}
	v.D = deviceView{Code: d.UserCode, Client: d.Client, Lifetime: w.Manage.DeviceTokenLifetime()}
	w.render(rw, r, http.StatusOK, "device", v)
}

func (w *Web) decideDevice(rw http.ResponseWriter, r *http.Request) {
	by, sess, ok := w.session(rw, r)
	if !ok {
		return
	}
	approve := r.PostFormValue("decision") == "approve"
	err := w.Manage.DecideDevice(r.Context(), by, r.PostFormValue("code"), approve, r.PostFormValue("scope"))
	if err != nil {
		text, status, ok := message(err)
		if !ok {
			w.fail(rw, r, err)
			return
		}
		w.render(rw, r, status, "device", view{Title: "Sign in a command-line tool", User: &by.User, CSRF: sess.CSRF, Error: text, D: deviceView{}})
		return
	}
	done := "denied"
	if approve {
		done = "approved"
	}
	w.redirect(rw, r, "/device?done="+done)
}
