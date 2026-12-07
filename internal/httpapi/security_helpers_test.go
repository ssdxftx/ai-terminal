package httpapi

import "github.com/ssdxftx/ai-terminal/internal/db"

func dbJobOwner(userID int64) db.JobOwner {
	return db.JobOwner{UserID: &userID}
}
