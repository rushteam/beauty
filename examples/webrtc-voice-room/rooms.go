package main

import (
	"crypto/rand"
	"slices"
	"strings"
	"sync"
	"time"

	pion "github.com/pion/webrtc/v4"

	"github.com/rushteam/beauty/pkg/media/webrtc/sfu"
	"github.com/rushteam/beauty/pkg/orchestration/delayqueue"
)

type voiceRooms struct {
	mu      sync.Mutex // 保护房间和会话状态，串行化快照发布。
	rooms   map[string]*voiceRoom
	api     *pion.API
	expiry  *delayqueue.Queue
	grace   time.Duration
	ice     voiceICE
	quality *voiceQualityMetrics
}

type voiceRoom struct {
	id      string
	media   *sfu.Room
	members map[string]*roomMember // 按私有会话凭证索引。
}

type roomMember struct {
	id         string
	token      string
	owner      bool
	generation uint64
	link       *roomLink
}

type roomLink struct {
	room    *voiceRoom
	member  *roomMember
	peer    *sfu.Participant
	updates chan sfu.Message // 写端只保留最新的完整快照。
}

type memberView struct {
	ID       string `json:"id"`
	Owner    bool   `json:"owner"`
	Online   bool   `json:"online"`
	StreamID string `json:"streamId"`
}

type roomWelcome struct {
	ID            string             `json:"id"`
	Token         string             `json:"token"`
	Members       []memberView       `json:"members"`
	ICEServers    []browserICEServer `json:"iceServers,omitempty"`
	ReportQuality bool               `json:"reportQuality,omitempty"`
}

func newVoiceRooms(api *pion.API, grace time.Duration) *voiceRooms {
	return &voiceRooms{
		rooms: make(map[string]*voiceRoom), api: api, expiry: delayqueue.New(), grace: grace,
	}
}

func (s *voiceRooms) create() (roomID, token string) {
	id := rand.Text()
	owner := &roomMember{id: rand.Text(), token: rand.Text(), owner: true}
	room := &voiceRoom{
		id: id, media: sfu.NewRoom(s.api, sfu.WithName(id), sfu.WithICEServers(s.ice.server...)),
		members: map[string]*roomMember{owner.token: owner},
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rooms[id] = room
	s.scheduleExpiry(room, owner)
	return id, owner.token
}

func (s *voiceRooms) join(roomID, token string, send func(sfu.Message) error) (*roomLink, roomWelcome, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	room := s.rooms[roomID]
	if room == nil {
		return nil, roomWelcome{}, "room.unavailable", nil
	}

	member := room.members[token]
	switch {
	case token == "":
		member = &roomMember{id: rand.Text(), token: rand.Text()}
	case member == nil:
		return nil, roomWelcome{}, "session.expired", nil
	}

	// 每条连接用独立的 SFU ID。旧连接晚退出时只清理自己的媒体轨道。
	peer, err := room.media.Join(rand.Text(), send)
	if err != nil {
		return nil, roomWelcome{}, "", err
	}
	link := &roomLink{room: room, member: member, peer: peer, updates: make(chan sfu.Message, 1)}
	if member.link != nil {
		member.link.publish(roomMessage("session.replaced", nil))
	}
	room.members[member.token] = member
	member.link = link
	member.generation++
	s.expiry.Cancel(member.token)
	members := room.snapshot()
	room.broadcast(members, link)
	return link, roomWelcome{
		ID: member.id, Token: member.token, Members: members,
		ICEServers:    s.ice.browserServers(time.Now(), member.id),
		ReportQuality: s.quality != nil,
	}, "", nil
}

func (s *voiceRooms) disconnect(link *roomLink) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active(link) {
		return
	}
	link.member.link = nil
	s.scheduleExpiry(link.room, link.member)
	link.room.broadcast(link.room.snapshot(), nil)
}

func (s *voiceRooms) leave(link *roomLink, closeRoom bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active(link) {
		return
	}
	if closeRoom && !link.member.owner {
		return
	}
	if link.member.owner {
		s.closeRoom(link.room)
		return
	}
	delete(link.room.members, link.member.token)
	link.publish(roomMessage("session.left", nil))
	link.room.broadcast(link.room.snapshot(), nil)
}

func (s *voiceRooms) active(link *roomLink) bool {
	return s.rooms[link.room.id] == link.room &&
		link.room.members[link.member.token] == link.member && link.member.link == link
}

func (s *voiceRooms) scheduleExpiry(room *voiceRoom, member *roomMember) {
	generation := member.generation
	s.expiry.Schedule(member.token, s.grace, func() {
		s.expire(room, member, generation)
	})
}

func (s *voiceRooms) expire(room *voiceRoom, member *roomMember, generation uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Cancel 可能遇到已经开始执行的回调。代际检查也覆盖重连后再次掉线的情况。
	if s.rooms[room.id] != room || room.members[member.token] != member ||
		member.generation != generation || member.link != nil {
		return
	}
	if member.owner {
		s.closeRoom(room)
		return
	}
	delete(room.members, member.token)
	room.broadcast(room.snapshot(), nil)
}

func (s *voiceRooms) closeRoom(room *voiceRoom) {
	delete(s.rooms, room.id)
	closed := roomMessage("room.closed", nil)
	for _, member := range room.members {
		s.expiry.Cancel(member.token)
		if member.link != nil {
			member.link.publish(closed)
		}
	}
}

func (r *voiceRoom) snapshot() []memberView {
	members := make([]memberView, 0, len(r.members))
	for _, member := range r.members {
		view := memberView{ID: member.id, Owner: member.owner, Online: member.link != nil}
		if member.link != nil {
			// SFU 转发轨道的 MediaStream ID 与这一条媒体连接的 ID 相同。
			view.StreamID = member.link.peer.ID()
		}
		members = append(members, view)
	}
	slices.SortFunc(members, func(a, b memberView) int {
		if a.Owner != b.Owner {
			if a.Owner {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	return members
}

func (r *voiceRoom) broadcast(members []memberView, except *roomLink) {
	update := roomMessage("room.snapshot", members)
	for _, member := range r.members {
		if member.link != nil && member.link != except {
			member.link.publish(update)
		}
	}
}

func (l *roomLink) publish(update sfu.Message) {
	select {
	case <-l.updates:
	default:
	}
	l.updates <- update
}
