package app

import (
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"nodebridge/internal/store"
)

const maxNodeComments = 100

var (
	errCommentMissing = errors.New("服务器或评论不存在")
	errCommentDenied  = errors.New("只能删除自己的评论")
	errCommentLimit   = errors.New("该服务器已有 100 条评论，请先清理旧评论")
)

type commentView struct {
	ID        string    `json:"id"`
	Author    string    `json:"author"`
	Content   string    `json:"content"`
	Created   time.Time `json:"created"`
	CanDelete bool      `json:"can_delete"`
}

func viewComment(c store.Comment, u store.User) commentView {
	// A recreated account must not inherit the old author's permissions.
	allowed := u.Admin || (u.Username == c.Author && u.Created.Equal(c.AuthorCreated))
	return commentView{c.ID, c.Author, c.Content, c.Created, allowed}
}

func commentError(w http.ResponseWriter, err error) {
	switch err {
	case errCommentMissing:
		fail(w, 404, err.Error())
	case errCommentDenied:
		fail(w, 403, err.Error())
	case errCommentLimit:
		fail(w, 409, err.Error())
	default:
		fail(w, 500, "无法读写评论")
	}
}

func (h *Hub) comments(w http.ResponseWriter, r *http.Request, u store.User) {
	id := r.PathValue("id")
	items := []commentView{}
	err := h.Store.View(func(s store.State) error {
		if node, ok := s.Nodes[id]; !ok || !node.VisibleTo(u) {
			return errCommentMissing
		}
		comments := s.Comments[id]
		for i := len(comments) - 1; i >= 0; i-- {
			items = append(items, viewComment(comments[i], u))
		}
		return nil
	})
	if err != nil {
		commentError(w, err)
		return
	}
	respond(w, 200, items)
}

func (h *Hub) publishComment(w http.ResponseWriter, r *http.Request, u store.User) {
	var p struct {
		Content string `json:"content"`
	}
	if !decode(w, r, &p) {
		return
	}
	p.Content = strings.TrimSpace(p.Content)
	if p.Content == "" || utf8.RuneCountInString(p.Content) > 500 {
		fail(w, 400, "评论需为 1–500 个字符")
		return
	}
	id := r.PathValue("id")
	c := store.Comment{ID: randomToken(), Author: u.Username, AuthorCreated: u.Created, Content: p.Content, Created: time.Now().UTC()}
	err := h.Store.Update(func(s *store.State) error {
		if node, ok := s.Nodes[id]; !ok || !node.VisibleTo(u) {
			return errCommentMissing
		}
		if len(s.Comments[id]) >= maxNodeComments {
			return errCommentLimit
		}
		if s.Comments == nil {
			s.Comments = make(map[string][]store.Comment)
		}
		s.Comments[id] = append(s.Comments[id], c)
		s.Record(u.Username, "comment.publish", id+"/"+c.ID)
		return nil
	})
	if err != nil {
		commentError(w, err)
		return
	}
	respond(w, 201, viewComment(c, u))
}

func (h *Hub) deleteComment(w http.ResponseWriter, r *http.Request, u store.User) {
	id := r.PathValue("id")
	err := h.Store.Update(func(s *store.State) error {
		if node, ok := s.Nodes[id]; !ok || !node.VisibleTo(u) {
			return errCommentMissing
		}
		comments := s.Comments[id]
		for i, c := range comments {
			if c.ID != r.PathValue("comment") {
				continue
			}
			if !viewComment(c, u).CanDelete {
				return errCommentDenied
			}
			s.Comments[id] = append(comments[:i], comments[i+1:]...)
			s.Record(u.Username, "comment.delete", id+"/"+c.ID)
			return nil
		}
		return errCommentMissing
	})
	if err != nil {
		commentError(w, err)
		return
	}
	respond(w, 200, map[string]bool{"ok": true})
}
