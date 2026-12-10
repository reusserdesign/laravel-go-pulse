package pulse

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"
	"strings"

	"go.laravel.com/auth"
)

// User is how the Application Usage card shows a user: a name, a line under
// it such as an email address, and an avatar's URL.
type User struct {
	Name   string
	Extra  string
	Avatar string
}

// UserResolver returns the users of ids, by ID, for the Application Usage
// card. Users it leaves out show as "ID: 42".
type UserResolver func(ctx context.Context, ids []string) (map[string]User, error)

// modelUsers finds each user with auth.ModelUsers and shows its Name, Email
// and Avatar fields, with a Gravatar when it has no avatar, as PHP's Users
// resolver does.
func modelUsers[U auth.Authenticatable](ctx context.Context, ids []string) (map[string]User, error) {
	users := map[string]User{}
	for _, id := range ids {
		found, err := auth.ModelUsers[U]{}.Find(ctx, id)
		if err != nil {
			return nil, err
		}
		if found != nil {
			users[id] = describe(found)
		}
	}

	return users, nil
}

// describe reads a user's Name, Email and Avatar fields.
func describe(user any) User {
	value := reflect.ValueOf(user)
	for value.Kind() == reflect.Pointer && !value.IsNil() {
		value = value.Elem()
	}
	field := func(name string) string {
		if value.Kind() != reflect.Struct {
			return ""
		}
		f := value.FieldByName(name)
		for f.IsValid() && f.Kind() == reflect.Pointer {
			if f.IsNil() {
				return ""
			}
			f = f.Elem()
		}
		if !f.IsValid() {
			return ""
		}
		if f.Kind() == reflect.String {
			return f.String()
		}

		return fmt.Sprint(f.Interface())
	}

	email := field("Email")
	described := User{Name: field("Name"), Extra: email, Avatar: field("Avatar")}
	if described.Avatar == "" {
		described.Avatar = gravatar(email)
	}

	return described
}

// gravatar returns the Gravatar of email, or the default one.
func gravatar(email string) string {
	if email == "" {
		return "https://gravatar.com/avatar?d=mp"
	}
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(email))))

	return "https://gravatar.com/avatar/" + hex.EncodeToString(sum[:]) + "?d=mp"
}

// resolveUsers returns the users of ids, with "ID: id" for those not found.
func (p *Pulse) resolveUsers(ctx context.Context, ids []string) map[string]User {
	users := map[string]User{}
	if len(ids) > 0 {
		found, err := p.users(ctx, ids)
		if err != nil {
			p.rescue(err)
		}
		for id, user := range found {
			users[id] = user
		}
	}
	for _, id := range ids {
		if _, ok := users[id]; !ok {
			users[id] = User{Name: "ID: " + id, Avatar: gravatar("")}
		}
	}

	return users
}
